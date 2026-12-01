package httputil

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/auth"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/hub"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/ws"
	"golang.org/x/crypto/bcrypt"
)

// realtimeFixture é um servidor HTTP real com um hub rodando, acessado por
// conexões WebSocket de verdade.
type realtimeFixture struct {
	*apiFixture
	hub       *hub.Hub
	serverURL string

	// stopHub cancela o hub e espera por ele; pode ser chamado duas vezes.
	stopHub func()
}

// newRealtimeFixture sobe o servidor com intervalos de heartbeat curtos
// para que conexões mortas sejam detectadas rápido.
func newRealtimeFixture(test *testing.T, pingInterval, pongTimeout time.Duration) *realtimeFixture {
	test.Helper()

	base := newFixture(test)

	configuration := base.server.configuration
	configuration.PingInterval = pingInterval
	configuration.PongTimeout = pongTimeout
	configuration.ClientQueueSize = 64

	realtime := hub.New(configuration, base.store, nil)
	requestContext, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		realtime.Run(requestContext)
	}()

	server := NewServer(configuration, base.store, auth.NewHasher(bcrypt.MinCost), base.issuer)
	server.SetHub(realtime)

	httpServer := httptest.NewServer(server.Routes())

	var once sync.Once
	stopHub := func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}

	test.Cleanup(func() {
		stopHub()
		httpServer.Close()
	})

	return &realtimeFixture{
		apiFixture: base,
		hub:        realtime,
		serverURL:  "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/ws",
		stopHub:    stopHub,
	}
}

// dial abre uma conexão WebSocket autenticada.
func (fixture *realtimeFixture) dial(token string) *websocket.Conn {
	fixture.test.Helper()

	requestContext, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	connection, _, failure := websocket.Dial(requestContext, fixture.serverURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if failure != nil {
		fixture.test.Fatalf("websocket.Dial() failed: %v", failure)
	}
	return connection
}

// waitOnline consulta o hub até a presença do usuário ser igual a want.
func (fixture *realtimeFixture) waitOnline(userID int64, want bool, timeout time.Duration) {
	fixture.test.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fixture.hub.IsOnline(userID) == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	fixture.test.Fatalf("user %d online=%v not reached within %s", userID, want, timeout)
}

// readPresence lê frames até chegar um evento de presença sobre userID.
func readPresence(test *testing.T, connection *websocket.Conn, userID int64, timeout time.Duration) ws.PresencePayload {
	test.Helper()

	requestContext, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	for {
		_, data, failure := connection.Read(requestContext)
		if failure != nil {
			test.Fatalf("no presence for user %d: %v", userID, failure)
		}

		var envelope ws.Envelope
		if failure := json.Unmarshal(data, &envelope); failure != nil || envelope.Type != ws.TypePresence {
			continue
		}
		var presence ws.PresencePayload
		if failure := json.Unmarshal(envelope.Data, &presence); failure != nil {
			test.Fatalf("decode presence: %v", failure)
		}
		if presence.UserID == userID {
			return presence
		}
	}
}

// seedPair cadastra alice e bob e abre uma conversa individual, para que
// cada um seja contato do outro.
func (fixture *realtimeFixture) seedPair() (alice, bob models.User, aliceToken, bobToken string) {
	fixture.test.Helper()

	alice = fixture.register("alice")
	bob = fixture.register("bob")
	aliceToken = fixture.login("alice")
	bobToken = fixture.login("bob")

	recorder := fixture.do(http.MethodPost, "/api/conversations", aliceToken, createConversationRequest{
		Type: models.ConversationDirect, Members: []int64{bob.ID},
	})
	if recorder.Code != http.StatusCreated {
		fixture.test.Fatalf("create conversation: status %d, body %s", recorder.Code, recorder.Body)
	}
	return alice, bob, aliceToken, bobToken
}

// TestWebSocketTwoClientsSeePresence cobre a Fase 4 com sockets reais: um
// contato fica sabendo quando o outro conecta e quando desconecta.
func TestWebSocketTwoClientsSeePresence(test *testing.T) {
	fixture := newRealtimeFixture(test, time.Minute, 2*time.Minute)
	alice, bob, aliceToken, bobToken := fixture.seedPair()

	bobConnection := fixture.dial(bobToken)
	defer bobConnection.CloseNow()
	fixture.waitOnline(bob.ID, true, time.Second)

	aliceConnection := fixture.dial(aliceToken)
	if presence := readPresence(test, bobConnection, alice.ID, 2*time.Second); !presence.Online {
		test.Error("bob should see alice online after she connects")
	}

	aliceConnection.Close(websocket.StatusNormalClosure, "bye")
	if presence := readPresence(test, bobConnection, alice.ID, 2*time.Second); presence.Online {
		test.Error("bob should see alice offline after she disconnects")
	}
}

// TestUnresponsiveClientIsRemoved cobre a Fase 9: uma conexão que para de
// responder aos pings é retirada do hub e seus contatos são avisados.
//
// coder/websocket só responde a um ping enquanto a conexão está sendo
// lida, então um cliente que nunca chama Read é exatamente um par que
// ficou em silêncio.
func TestUnresponsiveClientIsRemoved(test *testing.T) {
	fixture := newRealtimeFixture(test, 100*time.Millisecond, 500*time.Millisecond)
	alice, bob, aliceToken, bobToken := fixture.seedPair()

	bobConnection := fixture.dial(bobToken)
	defer bobConnection.CloseNow()
	fixture.waitOnline(bob.ID, true, time.Second)

	// Bob começa a ler antes de Alice conectar, para que os pings dele
	// sejam respondidos enquanto esperamos o cliente mudo expirar.
	silent := fixture.dial(aliceToken) // nunca lê: não vai responder aos pings
	defer silent.CloseNow()
	fixture.waitOnline(alice.ID, true, time.Second)
	if presence := readPresence(test, bobConnection, alice.ID, 2*time.Second); !presence.Online {
		test.Error("expected an online presence when the silent client connects")
	}

	if presence := readPresence(test, bobConnection, alice.ID, 2*time.Second); presence.Online {
		test.Error("expected an offline presence for the silent client")
	}
	fixture.waitOnline(alice.ID, false, time.Second)

	if !fixture.hub.IsOnline(bob.ID) {
		test.Error("the responsive client must stay connected")
	}
}

// TestConnectionsDoNotLeakGoroutines cobre a checagem de vazamento da
// Fase 9: ciclos repetidos de conectar/desconectar deixam o número de
// goroutines onde começou.
func TestConnectionsDoNotLeakGoroutines(test *testing.T) {
	fixture := newRealtimeFixture(test, time.Minute, 2*time.Minute)
	alice := fixture.register("alice")
	token := fixture.login("alice")

	cycle := func() {
		connection := fixture.dial(token)
		fixture.waitOnline(alice.ID, true, time.Second)
		connection.Close(websocket.StatusNormalClosure, "cycle")
		fixture.waitOnline(alice.ID, false, time.Second)
	}

	// Um ciclo de aquecimento deixa o cliente e o servidor HTTP
	// estabilizarem suas goroutines de longa duração antes de medir a base.
	cycle()
	time.Sleep(100 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	for index := 0; index < 30; index++ {
		cycle()
	}

	// As goroutines terminam de forma assíncrona após o handshake de close.
	const tolerance = 3
	deadline := time.Now().Add(3 * time.Second)
	for {
		now := runtime.NumGoroutine()
		if now <= baseline+tolerance {
			return
		}
		if time.Now().After(deadline) {
			test.Fatalf("goroutines leaked: baseline %d, after 30 cycles %d", baseline, now)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestShutdownClosesSocketsWithGoingAway cobre a Fase 10 com um socket
// real: o cliente recebe server.shutdown e depois um close GoingAway.
func TestShutdownClosesSocketsWithGoingAway(test *testing.T) {
	fixture := newRealtimeFixture(test, time.Minute, 2*time.Minute)
	alice := fixture.register("alice")
	connection := fixture.dial(fixture.login("alice"))
	defer connection.CloseNow()
	fixture.waitOnline(alice.ID, true, time.Second)

	fixture.stopHub()

	requestContext, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	sawShutdown := false
	for {
		_, data, failure := connection.Read(requestContext)
		if failure != nil {
			if got := websocket.CloseStatus(failure); got != websocket.StatusGoingAway {
				test.Errorf("close status: got %v, want %v (err: %v)", got, websocket.StatusGoingAway, failure)
			}
			break
		}
		var envelope ws.Envelope
		if json.Unmarshal(data, &envelope) == nil && envelope.Type == ws.TypeServerShutdown {
			sawShutdown = true
		}
	}
	if !sawShutdown {
		test.Error("the client did not receive server.shutdown before the close")
	}
}
