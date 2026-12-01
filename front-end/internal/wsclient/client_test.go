package wsclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fastOptions deixa os tempos curtos para os testes.
var fastOptions = Options{
	BackoffBase:   10 * time.Millisecond,
	BackoffMax:    50 * time.Millisecond,
	ShutdownDelay: 10 * time.Millisecond,
	PingInterval:  time.Hour,
}

// fakeServer é um servidor WebSocket de teste. handle recebe cada conexão aceita e o número dela (1, 2, ...).
func fakeServer(test *testing.T, handle func(affectedRows int64, connection *websocket.Conn, request *http.Request)) *httptest.Server {
	test.Helper()
	var count atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer valido" {
			http.Error(writer, "token inválido", http.StatusUnauthorized)
			return
		}
		connection, failure := websocket.Accept(writer, request, nil)
		if failure != nil {
			return
		}
		handle(count.Add(1), connection, request)
	}))
	test.Cleanup(server.Close)
	return server
}

func wsURL(test *testing.T, server *httptest.Server) string {
	test.Helper()
	username, failure := URLFromServer(server.URL)
	if failure != nil {
		test.Fatal(failure)
	}
	return username
}

// waitState espera o estado chegar pelo canal de estados.
func waitState(test *testing.T, states <-chan string, want string) {
	test.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case value := <-states:
			if value == want {
				return
			}
		case <-timeout:
			test.Fatalf("estado %q não chegou", want)
		}
	}
}

func newTestClient(serverURL, token string) (*Client, chan string) {
	states := make(chan string, 32)
	client := New(serverURL, func() string { return token }, fastOptions)
	client.OnState = func(value string) { states <- value }
	return client, states
}

func TestURLFromServer(test *testing.T) {
	cases := map[string]string{
		"http://localhost:8080":     "ws://localhost:8080/ws",
		"https://chat.exemplo.com/": "wss://chat.exemplo.com/ws",
		"https://exemplo.com/base":  "wss://exemplo.com/base/ws",
	}
	for input, want := range cases {
		if got, failure := URLFromServer(input); failure != nil || got != want {
			test.Errorf("URLFromServer(%q) = %q, %v; esperava %q", input, got, failure, want)
		}
	}
	if _, failure := URLFromServer("ftp://x"); failure == nil {
		test.Error("esquema ftp deveria falhar")
	}
}

func TestSendAndReceive(test *testing.T) {
	server := fakeServer(test, func(_ int64, connection *websocket.Conn, request *http.Request) {
		// Eco: devolve cada frame recebido.
		for {
			messageType, data, failure := connection.Read(request.Context())
			if failure != nil {
				return
			}
			connection.Write(request.Context(), messageType, data)
		}
	})
	client, states := newTestClient(wsURL(test, server), "valido")
	if failure := client.Send(Envelope{Type: "sync"}); !errors.Is(failure, ErrNotConnected) {
		test.Fatalf("Send sem conexão = %v", failure)
	}

	requestContext, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(requestContext) }()
	waitState(test, states, StateConnected)

	envelope, _ := NewEnvelope("message.read", map[string]any{"conversation_id": 1, "up_to_sequence": 3})
	if failure := client.Send(envelope); failure != nil {
		test.Fatal(failure)
	}
	select {
	case got := <-client.Received():
		if got.Type != "message.read" || string(got.Data) != `{"conversation_id":1,"up_to_sequence":3}` {
			test.Errorf("recebido = %s %s", got.Type, got.Data)
		}
	case <-time.After(3 * time.Second):
		test.Fatal("eco não chegou")
	}

	cancel()
	if failure := <-done; !errors.Is(failure, context.Canceled) {
		test.Errorf("Run = %v", failure)
	}
	if client.State() != StateDisconnected {
		test.Errorf("estado final = %s", client.State())
	}
}

func TestReconnectsAfterDrop(test *testing.T) {
	server := fakeServer(test, func(affectedRows int64, connection *websocket.Conn, request *http.Request) {
		if affectedRows == 1 {
			connection.CloseNow() // derruba a primeira conexão
			return
		}
		connection.Read(request.Context()) // mantém as seguintes abertas
	})
	client, states := newTestClient(wsURL(test, server), "valido")
	var connects atomic.Int64
	client.OnConnected = func() { connects.Add(1) }

	requestContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	go client.Run(requestContext)

	waitState(test, states, StateConnected)
	waitState(test, states, StateConnecting)
	waitState(test, states, StateConnected)
	if got := connects.Load(); got != 2 {
		test.Errorf("OnConnected chamado %d vezes, esperava 2", got)
	}
}

func TestRetriesWhileServerIsDown(test *testing.T) {
	var serverReady atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !serverReady.Load() {
			http.Error(writer, "fora do ar", http.StatusServiceUnavailable)
			return
		}
		connection, failure := websocket.Accept(writer, request, nil)
		if failure == nil {
			connection.Read(request.Context())
		}
	}))
	defer server.Close()
	client, states := newTestClient(wsURL(test, server), "valido")

	requestContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	go client.Run(requestContext)

	waitState(test, states, StateDisconnected)
	serverReady.Store(true)
	waitState(test, states, StateConnected)
}

func TestStopsOnUnauthorized(test *testing.T) {
	server := fakeServer(test, func(int64, *websocket.Conn, *http.Request) {})
	client, _ := newTestClient(wsURL(test, server), "expirado")

	done := make(chan error, 1)
	go func() { done <- client.Run(context.Background()) }()
	select {
	case failure := <-done:
		if !errors.Is(failure, ErrUnauthorized) {
			test.Fatalf("Run = %v, esperava ErrUnauthorized", failure)
		}
	case <-time.After(3 * time.Second):
		test.Fatal("Run não parou após 401")
	}
}

func TestServerShutdownTriggersReconnect(test *testing.T) {
	server := fakeServer(test, func(affectedRows int64, connection *websocket.Conn, request *http.Request) {
		if affectedRows == 1 {
			connection.Write(request.Context(), websocket.MessageText, []byte(`{"type":"server.shutdown"}`))
			connection.Close(websocket.StatusGoingAway, "")
			return
		}
		connection.Read(request.Context())
	})
	client, states := newTestClient(wsURL(test, server), "valido")
	var connects atomic.Int64
	client.OnConnected = func() { connects.Add(1) }

	requestContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	go client.Run(requestContext)

	waitState(test, states, StateConnected)
	waitState(test, states, StateConnecting)
	waitState(test, states, StateConnected)
	if connects.Load() != 2 {
		test.Errorf("conexões = %d", connects.Load())
	}
	select {
	case envelope := <-client.Received():
		test.Errorf("server.shutdown não deveria ser repassado: %+v", envelope)
	default:
	}
}

func TestHeartbeatDetectsDeadConnection(test *testing.T) {
	// O servidor aceita mas nunca lê: o pong não volta e o ping expira.
	block := make(chan struct{})
	test.Cleanup(func() { close(block) })
	server := fakeServer(test, func(affectedRows int64, connection *websocket.Conn, request *http.Request) {
		if affectedRows == 1 {
			<-block
			return
		}
		connection.Read(request.Context())
	})
	options := fastOptions
	options.PingInterval = 20 * time.Millisecond
	options.PingTimeout = 50 * time.Millisecond
	states := make(chan string, 32)
	client := New(wsURL(test, server), func() string { return "valido" }, options)
	client.OnState = func(value string) { states <- value }

	requestContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	go client.Run(requestContext)

	waitState(test, states, StateConnected)
	waitState(test, states, StateConnecting)
	waitState(test, states, StateConnected)
}

func TestBackoffGrowsWithJitterAndCap(test *testing.T) {
	baseDelay, maxDelay := time.Second, 30*time.Second
	lowestJitter := func() float64 { return 0 }
	highestJitter := func() float64 { return 1 }
	cases := []struct {
		attempt          int
		wantMin, wantMax time.Duration
	}{
		{0, 500 * time.Millisecond, time.Second},
		{1, time.Second, 2 * time.Second},
		{2, 2 * time.Second, 4 * time.Second},
		{5, 15 * time.Second, 30 * time.Second},
		{60, 15 * time.Second, 30 * time.Second},
	}
	for _, testCase := range cases {
		if got := backoff(testCase.attempt, baseDelay, maxDelay, lowestJitter); got != testCase.wantMin {
			test.Errorf("backoff(%d) mínimo = %v, esperava %v", testCase.attempt, got, testCase.wantMin)
		}
		if got := backoff(testCase.attempt, baseDelay, maxDelay, highestJitter); got != testCase.wantMax {
			test.Errorf("backoff(%d) máximo = %v, esperava %v", testCase.attempt, got, testCase.wantMax)
		}
	}
}
