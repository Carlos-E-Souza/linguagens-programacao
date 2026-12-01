package wsclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Tipos de envelope tratados pelo próprio cliente; os demais são repassados em Received.
const typeServerShutdown = "server.shutdown"

// Estados da conexão, iguais aos valores do evento connection:state.
const (
	StateConnected    = "connected"
	StateConnecting   = "connecting"
	StateDisconnected = "disconnected"
)

var (
	// ErrUnauthorized indica que o servidor recusou o token no handshake; o cliente para de tentar.
	ErrUnauthorized = errors.New("wsclient: token recusado pelo servidor")
	// ErrNotConnected indica que não há conexão aberta para enviar o envelope.
	ErrNotConnected = errors.New("wsclient: sem conexão")
	// ErrSendBufferFull indica que o buffer de saída está cheio.
	ErrSendBufferFull = errors.New("wsclient: buffer de envio cheio")

	errServerShutdown = errors.New("wsclient: servidor desligando")
)

// Envelope é o frame do protocolo: {"type": "...", "data": {...}}.
type Envelope struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data,omitempty"`
}

// NewEnvelope monta um envelope serializando data.
func NewEnvelope(kind string, data any) (Envelope, error) {
	encoded, failure := json.Marshal(data)
	if failure != nil {
		return Envelope{}, fmt.Errorf("wsclient: serializar %s: %w", kind, failure)
	}
	return Envelope{Type: kind, Data: encoded}, nil
}

// Options ajusta os tempos do cliente. Valores zero usam os padrões.
type Options struct {
	PingInterval       time.Duration // intervalo do heartbeat (padrão 25s)
	PingTimeout        time.Duration // prazo para o pong (padrão 10s)
	WriteTimeout       time.Duration // prazo de cada escrita (padrão 10s)
	DialTimeout        time.Duration // prazo do handshake (padrão 10s)
	BackoffBase        time.Duration // primeira espera da reconexão (padrão 1s)
	BackoffMax         time.Duration // espera máxima da reconexão (padrão 30s)
	ShutdownDelay      time.Duration // espera após server.shutdown (padrão 2s)
	SendBufferSize     int           // tamanho do canal de envio (padrão 64)
	ReceivedBufferSize int           // tamanho do canal Received (padrão 64)
}

func (options *Options) withDefaults() {
	setDefault := func(duration *time.Duration, value time.Duration) {
		if *duration == 0 {
			*duration = value
		}
	}
	setDefault(&options.PingInterval, 25*time.Second)
	setDefault(&options.PingTimeout, 10*time.Second)
	setDefault(&options.WriteTimeout, 10*time.Second)
	setDefault(&options.DialTimeout, 10*time.Second)
	setDefault(&options.BackoffBase, time.Second)
	setDefault(&options.BackoffMax, 30*time.Second)
	setDefault(&options.ShutdownDelay, 2*time.Second)
	if options.SendBufferSize == 0 {
		options.SendBufferSize = 64
	}
	if options.ReceivedBufferSize == 0 {
		options.ReceivedBufferSize = 64
	}
}

// Client mantém uma conexão WebSocket com reconexão automática. Run controla o ciclo de vida; Send e Received
// são a entrada e a saída de envelopes.
type Client struct {
	url     string
	token   func() string
	options Options

	send     chan []byte
	received chan Envelope

	mutex     sync.Mutex
	state     string
	connected bool

	// OnState é chamada a cada mudança de estado (connected, connecting, disconnected).
	OnState func(state string)
	// OnConnected é chamada após cada conexão bem-sucedida (ex.: para sincronizar e reenviar a fila).
	OnConnected func()
}

// New cria um cliente para wsURL. token é consultado a cada tentativa de conexão.
func New(wsURL string, token func() string, options Options) *Client {
	options.withDefaults()
	return &Client{
		url:      wsURL,
		token:    token,
		options:  options,
		send:     make(chan []byte, options.SendBufferSize),
		received: make(chan Envelope, options.ReceivedBufferSize),
		state:    StateDisconnected,
	}
}

// URLFromServer converte a URL HTTP do servidor na URL do WebSocket (http→ws, https→wss, caminho /ws).
func URLFromServer(serverURL string) (string, error) {
	parsedURL, failure := url.Parse(serverURL)
	if failure != nil {
		return "", fmt.Errorf("wsclient: SERVER_URL inválida: %w", failure)
	}
	switch parsedURL.Scheme {
	case "http":
		parsedURL.Scheme = "ws"
	case "https":
		parsedURL.Scheme = "wss"
	default:
		return "", fmt.Errorf("wsclient: esquema %q não suportado em SERVER_URL", parsedURL.Scheme)
	}
	parsedURL.Path = strings.TrimRight(parsedURL.Path, "/") + "/ws"
	return parsedURL.String(), nil
}

// Received entrega os envelopes recebidos do servidor (exceto os tratados internamente).
func (client *Client) Received() <-chan Envelope {
	return client.received
}

// State devolve o estado atual da conexão.
func (client *Client) State() string {
	client.mutex.Lock()
	defer client.mutex.Unlock()
	return client.state
}

// Send coloca um envelope no buffer de saída. Falha sem bloquear se não houver conexão ou se o buffer estiver cheio;
// a garantia de entrega fica com a fila de pendentes, que reenvia o que não recebeu ACK.
func (client *Client) Send(envelope Envelope) error {
	data, failure := json.Marshal(envelope)
	if failure != nil {
		return fmt.Errorf("wsclient: serializar envelope: %w", failure)
	}
	client.mutex.Lock()
	connected := client.connected
	client.mutex.Unlock()
	if !connected {
		return ErrNotConnected
	}
	select {
	case client.send <- data:
		return nil
	default:
		return ErrSendBufferFull
	}
}

// Run conecta e mantém a conexão até requestContext ser cancelado (devolve requestContext.Err()) ou o servidor recusar o token
// (devolve ErrUnauthorized). Entre as tentativas espera com backoff exponencial e jitter.
func (client *Client) Run(requestContext context.Context) error {
	defer client.setState(StateDisconnected)
	attempt := 0
	for {
		// Primeira tentativa de um ciclo aparece como "conectando"; depois de uma falha, "sem conexão" até voltar.
		if attempt == 0 {
			client.setState(StateConnecting)
		}
		connection, failure := client.dial(requestContext)
		if failure != nil {
			if errors.Is(failure, ErrUnauthorized) {
				return failure
			}
			if requestContext.Err() != nil {
				return requestContext.Err()
			}
			client.setState(StateDisconnected)
			if !sleep(requestContext, backoff(attempt, client.options.BackoffBase, client.options.BackoffMax, rand.Float64)) {
				return requestContext.Err()
			}
			attempt++
			continue
		}

		attempt = 0
		client.setConnected(true)
		if client.OnConnected != nil {
			client.OnConnected()
		}
		failure = client.serve(requestContext, connection)
		client.setConnected(false)

		if requestContext.Err() != nil {
			return requestContext.Err()
		}
		if errors.Is(failure, errServerShutdown) {
			// O servidor avisou que vai desligar: dá um tempo para ele voltar antes de tentar de novo.
			client.setState(StateConnecting)
			if !sleep(requestContext, client.options.ShutdownDelay) {
				return requestContext.Err()
			}
		}
	}
}

// dial faz o handshake enviando o token no header Authorization.
func (client *Client) dial(requestContext context.Context) (*websocket.Conn, error) {
	dialContext, cancel := context.WithTimeout(requestContext, client.options.DialTimeout)
	defer cancel()
	header := http.Header{}
	if token := client.token(); token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	connection, response, failure := websocket.Dial(dialContext, client.url, &websocket.DialOptions{HTTPHeader: header})
	if failure != nil {
		if response != nil && response.StatusCode == http.StatusUnauthorized {
			return nil, ErrUnauthorized
		}
		return nil, failure
	}
	return connection, nil
}

// serve roda as goroutines de leitura e de escrita/heartbeat até uma delas falhar ou requestContext ser cancelado.
func (client *Client) serve(requestContext context.Context, connection *websocket.Conn) error {
	connectionContext, cancel := context.WithCancel(requestContext)
	defer cancel()

	errorChannel := make(chan error, 2)
	var waitGroup sync.WaitGroup
	waitGroup.Add(2)
	go func() {
		defer waitGroup.Done()
		errorChannel <- client.readLoop(connectionContext, connection)
	}()
	go func() {
		defer waitGroup.Done()
		errorChannel <- client.writeLoop(connectionContext, connection)
	}()

	var failure error
	select {
	case failure = <-errorChannel:
	case <-requestContext.Done():
		failure = requestContext.Err()
	}
	cancel()
	if requestContext.Err() != nil {
		connection.Close(websocket.StatusNormalClosure, "cliente encerrando")
	} else {
		connection.CloseNow()
	}
	waitGroup.Wait()
	return failure
}

func (client *Client) readLoop(requestContext context.Context, connection *websocket.Conn) error {
	for {
		_, data, failure := connection.Read(requestContext)
		if failure != nil {
			return failure
		}
		var envelope Envelope
		if failure := json.Unmarshal(data, &envelope); failure != nil || envelope.Type == "" {
			continue // frame inválido: ignora em vez de derrubar a conexão
		}
		if envelope.Type == typeServerShutdown {
			return errServerShutdown
		}
		select {
		case client.received <- envelope:
		case <-requestContext.Done():
			return requestContext.Err()
		}
	}
}

func (client *Client) writeLoop(requestContext context.Context, connection *websocket.Conn) error {
	ticker := time.NewTicker(client.options.PingInterval)
	defer ticker.Stop()
	for {
		select {
		case data := <-client.send:
			writeContext, cancel := context.WithTimeout(requestContext, client.options.WriteTimeout)
			failure := connection.Write(writeContext, websocket.MessageText, data)
			cancel()
			if failure != nil {
				return failure
			}
		case <-ticker.C:
			// O pong é lido pela goroutine de leitura; sem resposta no prazo, a conexão é considerada morta.
			pingContext, cancel := context.WithTimeout(requestContext, client.options.PingTimeout)
			failure := connection.Ping(pingContext)
			cancel()
			if failure != nil {
				return fmt.Errorf("wsclient: heartbeat: %w", failure)
			}
		case <-requestContext.Done():
			return requestContext.Err()
		}
	}
}

func (client *Client) setConnected(connected bool) {
	client.mutex.Lock()
	client.connected = connected
	client.mutex.Unlock()
	if connected {
		client.setState(StateConnected)
		return
	}
	// Descarta o que sobrou no buffer: foi escrito para uma conexão que não existe mais.
	for {
		select {
		case <-client.send:
		default:
			return
		}
	}
}

func (client *Client) setState(state string) {
	client.mutex.Lock()
	changed := client.state != state
	client.state = state
	client.mutex.Unlock()
	if changed && client.OnState != nil {
		client.OnState(state)
	}
}

// backoff calcula a espera da tentativa n: base·2ⁿ limitado a max, com jitter entre metade e o valor cheio.
func backoff(attempt int, baseDelay, maxDelay time.Duration, random func() float64) time.Duration {
	delay := maxDelay
	if attempt < 30 {
		if exponentialDelay := baseDelay << attempt; exponentialDelay > 0 && exponentialDelay < maxDelay {
			delay = exponentialDelay
		}
	}
	return delay/2 + time.Duration(random()*float64(delay/2))
}

// sleep espera delay ou até requestContext ser cancelado; devolve false se foi cancelado.
func sleep(requestContext context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-requestContext.Done():
		return false
	}
}
