package httputil

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/coder/websocket"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/hub"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/ws"
)

// stubHub registra as notificações que a camada REST envia a ele e
// informa um estado online fixo, para que os handlers sejam testados sem
// um hub real nem um socket real.
type stubHub struct {
	mutex         sync.Mutex
	notifications []hub.Notification
	online        map[int64]bool
}

func newStubHub() *stubHub {
	return &stubHub{online: make(map[int64]bool)}
}

func (stub *stubHub) Notify(requestContext context.Context, notification hub.Notification) {
	stub.mutex.Lock()
	defer stub.mutex.Unlock()
	stub.notifications = append(stub.notifications, notification)
}

func (stub *stubHub) Notifications() []hub.Notification {
	stub.mutex.Lock()
	defer stub.mutex.Unlock()

	notifications := make([]hub.Notification, len(stub.notifications))
	copy(notifications, stub.notifications)
	return notifications
}

func (stub *stubHub) IsOnline(userID int64) bool {
	stub.mutex.Lock()
	defer stub.mutex.Unlock()
	return stub.online[userID]
}

func (stub *stubHub) SetOnline(userID int64, online bool) {
	stub.mutex.Lock()
	defer stub.mutex.Unlock()
	stub.online[userID] = online
}

// Os métodos restantes satisfazem RealtimeHub mas não são usados aqui:
// estes testes exercitam só o lado REST.
func (stub *stubHub) NewClient(userID int64, connection *websocket.Conn) *hub.Client { return nil }
func (stub *stubHub) Register(client *hub.Client)                                    {}
func (stub *stubHub) Unregister(client *hub.Client)                                  {}
func (stub *stubHub) Submit(requestContext context.Context, client *hub.Client, envelope ws.Envelope, rawSize int) error {
	return nil
}

// TestCreateGroupNotifiesHub confere que a camada REST avisa o hub sobre
// uma nova conversa, o que faz os clientes conectados se atualizarem.
func TestCreateGroupNotifiesHub(test *testing.T) {
	fixture := newFixture(test)
	hubStub := newStubHub()
	fixture.server.SetHub(hubStub)

	fixture.register("alice")
	bob := fixture.register("bob")
	token := fixture.login("alice")

	recorder := fixture.do(http.MethodPost, "/api/conversations", token, createConversationRequest{
		Type: models.ConversationGroup, Name: "team", Members: []int64{bob.ID},
	})
	if got, want := recorder.Code, http.StatusCreated; got != want {
		test.Fatalf("status: got %d, want %d (%s)", got, want, recorder.Body)
	}

	notifications := hubStub.Notifications()
	if got, want := len(notifications), 1; got != want {
		test.Fatalf("notifications: got %d, want %d", got, want)
	}
	if got, want := notifications[0].Type, hub.NotifyConversationUpdated; got != want {
		test.Errorf("notification type: got %q, want %q", got, want)
	}
	if notifications[0].ConversationID == 0 {
		test.Error("notification has no conversation id")
	}
}

// TestRemoveMemberNotifiesHub cobre a outra mudança de participação.
func TestRemoveMemberNotifiesHub(test *testing.T) {
	fixture := newFixture(test)
	hubStub := newStubHub()
	fixture.server.SetHub(hubStub)

	fixture.register("alice")
	bob := fixture.register("bob")
	token := fixture.login("alice")

	recorder := fixture.do(http.MethodPost, "/api/conversations", token, createConversationRequest{
		Type: models.ConversationGroup, Name: "team", Members: []int64{bob.ID},
	})
	var conversation models.Conversation
	_ = json.Unmarshal(recorder.Body.Bytes(), &conversation)

	before := len(hubStub.Notifications())

	recorder = fixture.do(http.MethodDelete,
		"/api/conversations/"+itoa(conversation.ID)+"/members/"+itoa(bob.ID), token, nil)
	if got, want := recorder.Code, http.StatusOK; got != want {
		test.Fatalf("status: got %d, want %d (%s)", got, want, recorder.Body)
	}

	if got, want := len(hubStub.Notifications()), before+1; got != want {
		test.Errorf("notifications after removal: got %d, want %d", got, want)
	}
}

// TestPresenceReflectedInSearch confere que o indicador online chega ao cliente.
func TestPresenceReflectedInSearch(test *testing.T) {
	fixture := newFixture(test)
	hubStub := newStubHub()
	fixture.server.SetHub(hubStub)

	fixture.register("alice")
	bob := fixture.register("bob")
	token := fixture.login("alice")

	hubStub.SetOnline(bob.ID, true)

	recorder := fixture.do(http.MethodGet, "/api/users?search=bob", token, nil)
	if got, want := recorder.Code, http.StatusOK; got != want {
		test.Fatalf("status: got %d, want %d", got, want)
	}

	var results []userResult
	if failure := json.Unmarshal(recorder.Body.Bytes(), &results); failure != nil {
		test.Fatalf("decode results: %v", failure)
	}
	if got, want := len(results), 1; got != want {
		test.Fatalf("result count: got %d, want %d", got, want)
	}
	if !results[0].Online {
		test.Error("expected the user to be reported online")
	}
}

// TestWebSocketRequiresToken cobre a autenticação do handshake: um upgrade
// sem autenticação precisa ser recusado antes de a conexão ser
// estabelecida.
func TestWebSocketRequiresToken(test *testing.T) {
	fixture := newFixture(test)
	fixture.server.SetHub(newStubHub())

	cases := []struct {
		name   string
		header string
	}{
		{"no header", ""},
		{"malformed scheme", "Basic abc"},
		{"invalid token", "Bearer not-a-real-token"},
	}

	for _, testCase := range cases {
		test.Run(testCase.name, func(test *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/ws", nil)
			if testCase.header != "" {
				request.Header.Set("Authorization", testCase.header)
			}

			recorder := httptest.NewRecorder()
			fixture.handler.ServeHTTP(recorder, request)

			if got, want := recorder.Code, http.StatusUnauthorized; got != want {
				test.Errorf("status: got %d, want %d", got, want)
			}
		})
	}
}

// TestWebSocketUnavailableWithoutHub documenta o caminho do 503, que é o
// que uma instalação mal configurada veria em vez de um panic.
func TestWebSocketUnavailableWithoutHub(test *testing.T) {
	fixture := newFixture(test)

	request := httptest.NewRequest(http.MethodGet, "/ws", nil)
	request.Header.Set("Authorization", "Bearer "+fixture.login(fixture.register("alice").Username))

	recorder := httptest.NewRecorder()
	fixture.handler.ServeHTTP(recorder, request)

	if got, want := recorder.Code, http.StatusServiceUnavailable; got != want {
		test.Errorf("status: got %d, want %d (%s)", got, want, recorder.Body)
	}
}

// TestRemoveMemberNotifiesTheRemovedUser confere que o usuário removido é
// indicado na notificação: ele não é mais membro, então de outro modo o
// hub não lhe enviaria a atualização.
func TestRemoveMemberNotifiesTheRemovedUser(test *testing.T) {
	fixture := newFixture(test)
	hubStub := newStubHub()
	fixture.server.SetHub(hubStub)

	fixture.register("alice")
	bob := fixture.register("bob")
	token := fixture.login("alice")

	recorder := fixture.do(http.MethodPost, "/api/conversations", token, createConversationRequest{
		Type: models.ConversationGroup, Name: "team", Members: []int64{bob.ID},
	})
	var conversation models.Conversation
	_ = json.Unmarshal(recorder.Body.Bytes(), &conversation)

	recorder = fixture.do(http.MethodDelete,
		"/api/conversations/"+itoa(conversation.ID)+"/members/"+itoa(bob.ID), token, nil)
	if got, want := recorder.Code, http.StatusOK; got != want {
		test.Fatalf("status: got %d, want %d (%s)", got, want, recorder.Body)
	}

	notes := hubStub.Notifications()
	last := notes[len(notes)-1]
	if len(last.UserIDs) != 1 || last.UserIDs[0] != bob.ID {
		test.Errorf("notification extra recipients: got %v, want [%d]", last.UserIDs, bob.ID)
	}
}
