// Comando teste-carga simula vários usuários trocando mensagens em conversas
// diretas e grupos contra o servidor de chat real, coleta métricas do
// cliente (ACK, entrega, perdas, ordem) e do servidor (pprof) e grava um
// relatório em results/<execução>/report.{json,md}.
//
// Usuários e grupos têm nomes fixos e são reaproveitados entre execuções;
// cada execução só reenvia mensagens. Veja README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/client"
	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/metrics"
	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/profiler"
	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/report"
	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/scenario"
)

// password é a senha fixa de todos os usuários do teste.
const password = "carga-senha-123"

// setupParallelism limita as chamadas REST simultâneas na preparação.
const setupParallelism = 10

type runConfig struct {
	Prefix          string
	ServerURL       string
	PprofURL        string
	Users           int
	DirectPerUser   int
	GroupSizes      []int
	Rate            float64
	Duration        time.Duration
	Ramp            time.Duration
	Drain           time.Duration
	Receipts        bool
	Seed            int64
	SampleInterval  time.Duration
	OutputDirectory string
}

func main() {
	log.SetFlags(log.Ltime)
	log.SetPrefix("teste-carga: ")

	var configuration runConfig
	var groupSizes string
	flag.StringVar(&configuration.Prefix, "prefix", "carga", "prefixo dos usuários e grupos fixos")
	flag.StringVar(&configuration.ServerURL, "server", "http://localhost:8080", "URL HTTP do servidor")
	flag.StringVar(&configuration.PprofURL, "pprof", "http://localhost:6060", "URL do pprof do servidor (vazio desativa)")
	flag.IntVar(&configuration.Users, "users", 100, "usuários simultâneos")
	flag.IntVar(&configuration.DirectPerUser, "direct-per-user", 3, "conversas diretas iniciadas por usuário")
	flag.StringVar(&groupSizes, "group-sizes", "5,5,10,10,20,50", "tamanhos dos grupos, separados por vírgula")
	flag.Float64Var(&configuration.Rate, "rate", 1, "mensagens por segundo por usuário")
	flag.DurationVar(&configuration.Duration, "duration", 60*time.Second, "duração da fase de carga")
	flag.DurationVar(&configuration.Ramp, "ramp", 10*time.Second, "tempo para conectar todos os usuários")
	flag.DurationVar(&configuration.Drain, "drain", 5*time.Second, "espera por ACKs e entregas após parar de enviar")
	flag.BoolVar(&configuration.Receipts, "receipts", true, "destinatários enviam message.delivered e message.read")
	flag.Int64Var(&configuration.Seed, "seed", 1, "semente dos grupos e da escolha de conversas")
	flag.DurationVar(&configuration.SampleInterval, "sample", time.Second, "intervalo de amostragem do pprof")
	flag.StringVar(&configuration.OutputDirectory, "out", "results", "pasta dos relatórios")
	flag.Parse()

	sizes, failure := parseSizes(groupSizes)
	if failure != nil {
		log.Fatalf("-group-sizes: %v", failure)
	}
	configuration.GroupSizes = sizes

	requestContext, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if _, failure := run(requestContext, configuration); failure != nil {
		log.Fatalf("teste de carga falhou: %v", failure)
	}
}

func parseSizes(sizesText string) ([]int, error) {
	if strings.TrimSpace(sizesText) == "" {
		return nil, nil
	}
	var sizes []int
	for _, part := range strings.Split(sizesText, ",") {
		count, failure := strconv.Atoi(strings.TrimSpace(part))
		if failure != nil {
			return nil, failure
		}
		sizes = append(sizes, count)
	}
	return sizes, nil
}

// run executa todas as fases e devolve o resultado gravado em disco.
func run(requestContext context.Context, configuration runConfig) (report.Result, error) {
	if configuration.Rate <= 0 || configuration.Duration <= 0 {
		return report.Result{}, errors.New("rate e duration precisam ser positivos")
	}
	startedAt := time.Now()
	runID := startedAt.Format("20060102-150405")
	outputDirectory := filepath.Join(configuration.OutputDirectory, runID)
	if failure := os.MkdirAll(outputDirectory, 0o755); failure != nil {
		return report.Result{}, failure
	}

	plan, failure := scenario.Build(scenario.Config{
		Prefix: configuration.Prefix, Users: configuration.Users, DirectPerUser: configuration.DirectPerUser,
		GroupSizes: configuration.GroupSizes, Seed: configuration.Seed,
	})
	if failure != nil {
		return report.Result{}, failure
	}
	rest := &client.REST{BaseURL: configuration.ServerURL, HTTP: &http.Client{Timeout: 30 * time.Second}}
	wsURL, failure := client.WSURL(configuration.ServerURL)
	if failure != nil {
		return report.Result{}, failure
	}

	log.Printf("preparando %d usuários e %d conversas em %s", configuration.Users, len(plan.Conversations), configuration.ServerURL)
	users, usersCreated, failure := setupUsers(requestContext, rest, plan)
	if failure != nil {
		return report.Result{}, failure
	}
	groupsCreated, failure := setupConversations(requestContext, rest, plan, users)
	if failure != nil {
		return report.Result{}, failure
	}

	result := report.Result{
		RunID:     runID,
		StartedAt: startedAt,
		Config: report.Config{
			Prefix: configuration.Prefix, UsersCreated: usersCreated, GroupsCreated: groupsCreated,
			ServerURL: configuration.ServerURL, Users: configuration.Users, DirectConversations: configuration.Users * configuration.DirectPerUser,
			Groups: len(configuration.GroupSizes), GroupSizes: configuration.GroupSizes, Rate: configuration.Rate,
			Duration: configuration.Duration, Ramp: configuration.Ramp, Drain: configuration.Drain, Receipts: configuration.Receipts, Seed: configuration.Seed,
		},
	}

	// A linha do tempo começa quando a carga começa, depois da rampa.
	loadStart := time.Now().Add(configuration.Ramp)
	recorder := metrics.NewRecorder(loadStart)

	log.Printf("conectando %d usuários em %s", len(users), configuration.Ramp)
	connected := connectUsers(requestContext, users, wsURL, recorder, configuration)
	defer closeUsers(users)

	sampler := &profiler.Sampler{BaseURL: configuration.PprofURL, Interval: configuration.SampleInterval}
	result.PprofAvailable = configuration.PprofURL != "" && sampler.Available(requestContext)
	samplerContext, stopSampler := context.WithCancel(context.Background())
	samplesCh := make(chan []profiler.Sample, 1)
	cpuDone := make(chan bool, 1)
	if result.PprofAvailable {
		go func() { samplesCh <- sampler.Run(samplerContext, loadStart) }()
		go func() {
			failure := sampler.CaptureCPU(requestContext, int(configuration.Duration.Round(time.Second)/time.Second), filepath.Join(outputDirectory, "cpu.pprof"))
			cpuDone <- failure == nil
		}()
	} else {
		samplesCh <- nil
		cpuDone <- false
		log.Printf("pprof indisponível em %q; seguindo sem métricas do servidor", configuration.PprofURL)
	}

	log.Printf("carga: %.2f msg/s por usuário durante %s", configuration.Rate, configuration.Duration)
	generateLoad(requestContext, connected, recorder, configuration)
	result.Interrupted = requestContext.Err() != nil

	if requestContext.Err() == nil {
		log.Printf("drenando por %s", configuration.Drain)
		select {
		case <-requestContext.Done():
		case <-time.After(configuration.Drain):
		}
	}

	if result.PprofAvailable {
		if <-cpuDone {
			result.ProfileFiles = append(result.ProfileFiles, "cpu.pprof")
		}
		heapContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if sampler.CaptureHeap(heapContext, filepath.Join(outputDirectory, "heap.pprof")) == nil {
			result.ProfileFiles = append(result.ProfileFiles, "heap.pprof")
		}
		cancel()
	}
	stopSampler()
	result.Server = <-samplesCh

	closeUsers(users)
	result.Summary = recorder.Finalize()
	if failure := report.Write(outputDirectory, result); failure != nil {
		return result, failure
	}

	summary := result.Summary
	delivery := summary.DeliveryGroup
	if summary.DeliveryDirect.P95 > delivery.P95 {
		delivery = summary.DeliveryDirect
	}
	log.Printf("relatório em %s", filepath.Join(outputDirectory, "report.md"))
	log.Printf("enviadas %d · ACK %d · entregas %d/%d · p95 de entrega (pior tipo) %.1f ms",
		summary.Sent, summary.Acked, summary.Delivered, summary.ExpectedDeliveries, float64(delivery.P95)/float64(time.Millisecond))
	return result, nil
}

// forEach roda fn para 0..n-1 com no máximo setupParallelism ao mesmo tempo
// e devolve o primeiro erro.
func forEach(requestContext context.Context, count int, task func(index int) error) error {
	slots := make(chan struct{}, setupParallelism)
	var waitGroup sync.WaitGroup
	var once sync.Once
	var first error
	for index := 0; index < count; index++ {
		if requestContext.Err() != nil {
			break
		}
		slots <- struct{}{}
		waitGroup.Add(1)
		go func(index int) {
			defer func() { <-slots; waitGroup.Done() }()
			if failure := task(index); failure != nil {
				once.Do(func() { first = failure })
			}
		}(index)
	}
	waitGroup.Wait()
	if first != nil {
		return first
	}
	return requestContext.Err()
}

func setupUsers(requestContext context.Context, rest *client.REST, plan scenario.Plan) ([]*client.User, int, error) {
	users := make([]*client.User, len(plan.Usernames))
	var created atomic.Int64
	failure := forEach(requestContext, len(users), func(index int) error {
		isNew, failure := rest.EnsureUser(requestContext, plan.Usernames[index], password)
		if failure != nil {
			return failure
		}
		if isNew {
			created.Add(1)
		}
		token, userID, failure := rest.Login(requestContext, plan.Usernames[index], password)
		if failure != nil {
			return failure
		}
		users[index] = &client.User{ID: userID, Token: token}
		return nil
	})
	return users, int(created.Load()), failure
}

// setupConversations garante cada conversa do plano no servidor e preenche
// User.Conversations. O criador é o primeiro membro.
func setupConversations(requestContext context.Context, rest *client.REST, plan scenario.Plan, users []*client.User) (int, error) {
	conversationIDs := make([]int64, len(plan.Conversations))
	others := func(conversation scenario.Conversation, except int) []int64 {
		var result []int64
		for _, memberIndex := range conversation.Members {
			if memberIndex != except {
				result = append(result, users[memberIndex].ID)
			}
		}
		return result
	}

	var directs, groups []int
	for index, conversation := range plan.Conversations {
		if conversation.Kind == scenario.KindDirect {
			directs = append(directs, index)
		} else {
			groups = append(groups, index)
		}
	}

	failure := forEach(requestContext, len(directs), func(directIndex int) error {
		index := directs[directIndex]
		conversation := plan.Conversations[index]
		conversationID, failure := rest.CreateConversation(requestContext, users[conversation.Members[0]].Token, scenario.KindDirect, "", others(conversation, conversation.Members[0]))
		conversationIDs[index] = conversationID
		return failure
	})
	if failure != nil {
		return 0, failure
	}

	created := 0
	listed := map[int][]client.RemoteConversation{}
	for _, index := range groups {
		conversation := plan.Conversations[index]
		creator := conversation.Members[0]
		if _, found := listed[creator]; !found {
			list, failure := rest.ListConversations(requestContext, users[creator].Token)
			if failure != nil {
				return 0, failure
			}
			listed[creator] = list
		}
		memberIDs := append([]int64{users[creator].ID}, others(conversation, creator)...)
		conversationID, found, failure := client.EnsureGroup(listed[creator], conversation.Name, memberIDs)
		if failure != nil {
			return 0, failure
		}
		if !found {
			if conversationID, failure = rest.CreateConversation(requestContext, users[creator].Token, scenario.KindGroup, conversation.Name, others(conversation, creator)); failure != nil {
				return 0, failure
			}
			created++
		}
		conversationIDs[index] = conversationID
	}

	for userIndex, conversations := range plan.ByUser {
		for _, index := range conversations {
			conversation := plan.Conversations[index]
			users[userIndex].Conversations = append(users[userIndex].Conversations, client.UserConversation{
				ID: conversationIDs[index], Kind: conversation.Kind, Recipients: others(conversation, userIndex),
			})
		}
	}
	return created, nil
}

// connectUsers conecta os usuários espalhados ao longo da rampa e devolve os
// que conectaram. Falhas viram o erro "connect_failed" no relatório.
func connectUsers(requestContext context.Context, users []*client.User, wsURL string, recorder *metrics.Recorder, configuration runConfig) []*client.User {
	start := time.Now()
	var mutex sync.Mutex
	var waitGroup sync.WaitGroup
	var connected []*client.User
	for index, user := range users {
		timestamp := start.Add(time.Duration(index) * configuration.Ramp / time.Duration(len(users)))
		select {
		case <-requestContext.Done():
			waitGroup.Wait()
			return connected
		case <-time.After(time.Until(timestamp)):
		}
		waitGroup.Add(1)
		go func(user *client.User) {
			defer waitGroup.Done()
			dialContext, cancel := context.WithTimeout(requestContext, 10*time.Second)
			defer cancel()
			if failure := user.Connect(dialContext, wsURL, recorder, configuration.Receipts); failure != nil {
				log.Printf("conectar usuário %d: %v", user.ID, failure)
				recorder.Error("connect_failed")
				return
			}
			mutex.Lock()
			connected = append(connected, user)
			mutex.Unlock()
		}(user)
	}
	waitGroup.Wait()
	return connected
}

// generateLoad faz cada usuário enviar configuration.Rate mensagens por segundo, em
// conversas sorteadas, durante configuration.Duration.
func generateLoad(requestContext context.Context, users []*client.User, recorder *metrics.Recorder, configuration runConfig) {
	loadContext, cancel := context.WithTimeout(requestContext, configuration.Duration)
	defer cancel()
	interval := time.Duration(float64(time.Second) / configuration.Rate)
	var waitGroup sync.WaitGroup
	for _, user := range users {
		if len(user.Conversations) == 0 {
			continue
		}
		waitGroup.Add(1)
		go func(user *client.User) {
			defer waitGroup.Done()
			random := rand.New(rand.NewSource(configuration.Seed + user.ID))
			// Fase inicial aleatória para os envios não saírem todos juntos.
			select {
			case <-loadContext.Done():
				return
			case <-time.After(time.Duration(random.Int63n(int64(interval)))):
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for loadContext.Err() == nil {
				conversation := user.Conversations[random.Intn(len(user.Conversations))]
				if failure := user.Send(loadContext, conversation, recorder); failure != nil && loadContext.Err() == nil {
					recorder.Error("send_failed")
				}
				select {
				case <-loadContext.Done():
					return
				case <-ticker.C:
				}
			}
		}(user)
	}
	waitGroup.Wait()
}

func closeUsers(users []*client.User) {
	var waitGroup sync.WaitGroup
	for _, user := range users {
		waitGroup.Add(1)
		go func(user *client.User) { defer waitGroup.Done(); user.Close() }(user)
	}
	waitGroup.Wait()
}
