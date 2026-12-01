// Comando loadgen mede a vazão e a latência do servidor de chat com
// muitas conexões WebSocket simultâneas.
//
// Ele cadastra os próprios usuários, abre uma conexão por usuário, faz
// todos enviarem mensagens para um grupo compartilhado e informa a
// distribuição de latência dos ACKs.
//
// Uso:
//
//	go run ./cmd/loadgen -server http://localhost:8080 -clients 200 -messages 20
//
// Os valores padrão das flags são pequenos de propósito, então é seguro
// rodar a ferramenta contra um servidor local sem pensar muito.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

func main() {
	var (
		serverURL   = flag.String("server", "http://localhost:8080", "base HTTP URL of the server")
		clients     = flag.Int("clients", 100, "number of connected users")
		perClient   = flag.Int("messages", 10, "messages each client sends")
		runFor      = flag.Duration("duration", 0, "optional overall deadline")
		reportEvery = flag.Duration("report", 0, "optional progress interval")
	)
	flag.Parse()

	if failure := run(*serverURL, *clients, *perClient, *runFor, *reportEvery); failure != nil {
		log.Fatalf("loadgen failed: %v", failure)
	}
}

// loadStatistics reúne as latências e contagens observadas durante a execução.
type loadStatistics struct {
	mutex     sync.Mutex
	latencies []time.Duration
	sent      atomic.Int64
	acked     atomic.Int64
	failed    atomic.Int64
}

func (statistics *loadStatistics) record(delay time.Duration) {
	statistics.mutex.Lock()
	statistics.latencies = append(statistics.latencies, delay)
	statistics.mutex.Unlock()

	statistics.acked.Add(1)
}

// percentile devolve o p-ésimo percentil das latências registradas.
func (statistics *loadStatistics) percentile(fraction float64) time.Duration {
	statistics.mutex.Lock()
	defer statistics.mutex.Unlock()

	if len(statistics.latencies) == 0 {
		return 0
	}

	sorted := make([]time.Duration, len(statistics.latencies))
	copy(sorted, statistics.latencies)
	sort.Slice(sorted, func(left, right int) bool { return sorted[left] < sorted[right] })

	position := int(float64(len(sorted)-1) * fraction)
	return sorted[position]
}

func run(serverURL string, clients, perClient int, runFor, reportEvery time.Duration) error {
	requestContext := context.Background()
	if runFor > 0 {
		var cancel context.CancelFunc
		requestContext, cancel = context.WithTimeout(requestContext, runFor)
		defer cancel()
	}

	client := &http.Client{Timeout: 15 * time.Second}

	runID := rand.Int63()

	fmt.Printf("loadgen: registering %d users on %s\n", clients+1, serverURL)

	// Um dono cria o grupo; todos os outros entram nele.
	ownerToken, failure := registerAndLogin(requestContext, client, serverURL, fmt.Sprintf("load_owner_%d", runID))
	if failure != nil {
		return fmt.Errorf("register owner: %w", failure)
	}

	tokens := make([]string, 0, clients)
	memberIDs := make([]int64, 0, clients)

	for index := 0; index < clients; index++ {
		username := fmt.Sprintf("load_%d_%d", runID, index)

		token, userID, failure := registerLoginAndID(requestContext, client, serverURL, username)
		if failure != nil {
			return fmt.Errorf("register %s: %w", username, failure)
		}
		tokens = append(tokens, token)
		memberIDs = append(memberIDs, userID)
	}

	conversationID, failure := createGroup(requestContext, client, serverURL, ownerToken, memberIDs)
	if failure != nil {
		return fmt.Errorf("create group: %w", failure)
	}

	fmt.Printf("loadgen: group %d created, opening %d connections\n", conversationID, len(tokens))

	start := time.Now()
	statistics := &loadStatistics{}

	var waitGroup sync.WaitGroup

	// Relatório de progresso opcional, para uma execução longa não ficar muda.
	stopReport := make(chan struct{})
	if reportEvery > 0 {
		go func() {
			ticker := time.NewTicker(reportEvery)
			defer ticker.Stop()

			for {
				select {
				case <-stopReport:
					return
				case <-ticker.C:
					elapsed := time.Since(start).Seconds()
					fmt.Printf("  ... sent=%d acked=%d failed=%d elapsed=%.1fs rate=%.0f msg/s\n",
						statistics.sent.Load(), statistics.acked.Load(), statistics.failed.Load(),
						elapsed, float64(statistics.acked.Load())/elapsed)
				}
			}
		}()
	}

	for index, token := range tokens {
		waitGroup.Add(1)
		go func(clientIndex int, clientToken string) {
			defer waitGroup.Done()
			if failure := driveClient(requestContext, serverURL, clientToken, conversationID, perClient, clientIndex, statistics); failure != nil {
				statistics.failed.Add(1)
			}
		}(index, token)
	}

	waitGroup.Wait()
	close(stopReport)

	elapsed := time.Since(start)

	printReport(statistics, elapsed, clients)
	return nil
}

// driveClient abre uma conexão e envia suas mensagens, medindo o tempo de
// cada ACK.
func driveClient(requestContext context.Context, serverURL, token string, conversationID int64, count, clientIndex int, statistics *loadStatistics) error {
	wsURL := strings.Replace(serverURL, "http://", "ws://", 1)
	wsURL = strings.Replace(wsURL, "https://", "wss://", 1)
	wsURL += "/ws"

	dialContext, cancel := context.WithTimeout(requestContext, 15*time.Second)
	connection, _, failure := websocket.Dial(dialContext, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	cancel()
	if failure != nil {
		return fmt.Errorf("dial: %w", failure)
	}
	defer connection.Close(websocket.StatusNormalClosure, "")

	// A latência é medida por mensagem, então cada horário de envio precisa
	// ser pareado com o ACK que traz o seu client_id. O leitor registra os
	// horários de chegada indexados por esse ID e o remetente os recolhe,
	// o que mantém as duas goroutines independentes.
	acks := make(chan ackEvent, count+8)
	readError := make(chan error, 1)

	go func() {
		for {
			_, data, failure := connection.Read(requestContext)
			if failure != nil {
				readError <- failure
				return
			}

			var envelope struct {
				Type string `json:"type"`
				Data struct {
					ClientID string `json:"client_id"`
				} `json:"data"`
			}
			if failure := json.Unmarshal(data, &envelope); failure != nil {
				continue
			}
			if envelope.Type == "message.ack" {
				select {
				case acks <- ackEvent{clientID: envelope.Data.ClientID, sentAt: time.Now()}:
				default:
				}
			}
		}
	}()

	// sentAt associa cada client_id ao momento em que foi escrito.
	sentAt := make(map[string]time.Time, count)
	pending := make(map[string]bool, count)

	for index := 0; index < count; index++ {
		clientID := fmt.Sprintf("load-%d-%d-%d", clientIndex, index, time.Now().UnixNano())

		payload := map[string]any{
			"type": "message.send",
			"data": map[string]any{
				"client_id":       clientID,
				"conversation_id": conversationID,
				"body":            fmt.Sprintf("load message %d from client %d", index, clientIndex),
			},
		}

		encoded, failure := json.Marshal(payload)
		if failure != nil {
			return failure
		}

		writeContext, writeCancel := context.WithTimeout(requestContext, 10*time.Second)
		sendTime := time.Now()
		failure = connection.Write(writeContext, websocket.MessageText, encoded)
		writeCancel()
		if failure != nil {
			return fmt.Errorf("write: %w", failure)
		}

		sentAt[clientID] = sendTime
		pending[clientID] = true
		statistics.sent.Add(1)

		// Recolhe os ACKs que já chegaram, sem bloquear, para que o envio
		// acompanhe o servidor.
		drainAcks(statistics, acks, sentAt, pending)
	}

	deadline := time.After(30 * time.Second)

	for len(pending) > 0 {
		select {
		case event := <-acks:
			recordAck(statistics, event, sentAt, pending)
		case <-readError:
			return nil
		case <-deadline:
			return errors.New("timed out waiting for acknowledgements")
		}
	}

	return nil
}

// ackEvent é um ACK junto com o instante em que chegou.
type ackEvent struct {
	clientID string
	sentAt   time.Time
}

// drainAcks consome todos os ACKs disponíveis neste momento.
func drainAcks(statistics *loadStatistics, acks <-chan ackEvent, sentAt map[string]time.Time, pending map[string]bool) {
	for {
		select {
		case event := <-acks:
			recordAck(statistics, event, sentAt, pending)
		default:
			return
		}
	}
}

// recordAck pareia um ACK com o seu horário de envio e registra o tempo
// de ida e volta.
func recordAck(statistics *loadStatistics, event ackEvent, sentAt map[string]time.Time, pending map[string]bool) {
	if !pending[event.clientID] {
		// Um ACK de mensagem desconhecida ou já contada distorceria os
		// percentis.
		return
	}
	delete(pending, event.clientID)

	start, found := sentAt[event.clientID]
	if !found {
		return
	}

	latency := event.sentAt.Sub(start)
	if latency < 0 {
		return
	}
	statistics.record(latency)
}

func printReport(statistics *loadStatistics, elapsed time.Duration, clients int) {
	seconds := elapsed.Seconds()
	if seconds <= 0 {
		seconds = 1
	}

	fmt.Println()
	fmt.Println("================ loadgen report ================")
	fmt.Printf("clients:          %d\n", clients)
	fmt.Printf("messages sent:    %d\n", statistics.sent.Load())
	fmt.Printf("messages acked:   %d\n", statistics.acked.Load())
	fmt.Printf("failures:         %d\n", statistics.failed.Load())
	fmt.Printf("elapsed:          %s\n", elapsed.Round(time.Millisecond))
	fmt.Printf("throughput:       %.0f msg/s\n", float64(statistics.acked.Load())/seconds)
	fmt.Printf("latency p50:      %s\n", statistics.percentile(0.50).Round(time.Microsecond))
	fmt.Printf("latency p90:      %s\n", statistics.percentile(0.90).Round(time.Microsecond))
	fmt.Printf("latency p99:      %s\n", statistics.percentile(0.99).Round(time.Microsecond))
	fmt.Printf("goroutines:       %d\n", runtime.NumGoroutine())

	var memoryStats runtime.MemStats
	runtime.ReadMemStats(&memoryStats)
	fmt.Printf("heap in use:      %.1f MiB\n", float64(memoryStats.HeapInuse)/(1024*1024))
	fmt.Println("================================================")
}

func registerAndLogin(requestContext context.Context, client *http.Client, serverURL, username string) (string, error) {
	token, _, failure := registerLoginAndID(requestContext, client, serverURL, username)
	return token, failure
}

func registerLoginAndID(requestContext context.Context, client *http.Client, serverURL, username string) (string, int64, error) {
	registerBody := map[string]any{
		"username":     username,
		"display_name": username,
		"password":     "loadgen-password",
	}

	var created struct {
		ID int64 `json:"id"`
	}
	if failure := postJSON(requestContext, client, serverURL+"/api/auth/register", "", registerBody, &created); failure != nil {
		return "", 0, failure
	}

	var loggedIn struct {
		Token string `json:"token"`
	}
	if failure := postJSON(requestContext, client, serverURL+"/api/auth/login", "", map[string]any{
		"username": username, "password": "loadgen-password",
	}, &loggedIn); failure != nil {
		return "", 0, failure
	}

	return loggedIn.Token, created.ID, nil
}

func createGroup(requestContext context.Context, client *http.Client, serverURL, token string, members []int64) (int64, error) {
	body := map[string]any{
		"type":    "group",
		"name":    "loadgen",
		"members": members,
	}

	var created struct {
		ID int64 `json:"id"`
	}
	if failure := postJSON(requestContext, client, serverURL+"/api/conversations", token, body, &created); failure != nil {
		return 0, failure
	}

	return created.ID, nil
}

func postJSON(requestContext context.Context, client *http.Client, url, token string, body, result any) error {
	encoded, failure := json.Marshal(body)
	if failure != nil {
		return failure
	}

	request, failure := http.NewRequestWithContext(requestContext, http.MethodPost, url, strings.NewReader(string(encoded)))
	if failure != nil {
		return failure
	}
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}

	response, failure := client.Do(request)
	if failure != nil {
		return failure
	}
	defer response.Body.Close()

	if response.StatusCode >= 300 {
		return fmt.Errorf("%s returned %s", url, response.Status)
	}

	return json.NewDecoder(response.Body).Decode(result)
}
