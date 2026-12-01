package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/cache"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/events"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/queue"
)

type emitted struct {
	name string
	data any
}

type emittedEvents struct {
	mutex  sync.Mutex
	values []emitted
}

func (emittedLog *emittedEvents) snapshot() []emitted {
	emittedLog.mutex.Lock()
	defer emittedLog.mutex.Unlock()
	return append([]emitted(nil), emittedLog.values...)
}

// liveSession monta uma sessão sem WebSocket (os envios viram no-op) com uma conversa entre os usuários 1 e 2. O
// REST responde com as mensagens 1..serverLast da conversa, todas do usuário 2.
func liveSession(test *testing.T) (*App, *session, *emittedEvents) {
	return liveSessionWithServer(test, 0)
}

func liveSessionWithServer(test *testing.T, serverLast int64) (*App, *session, *emittedEvents) {
	test.Helper()
	requestContext := context.Background()
	localCache, failure := cache.Open(filepath.Join(test.TempDir(), "cliente.db"))
	if failure != nil {
		test.Fatal(failure)
	}
	test.Cleanup(func() { localCache.Close() })
	currentUser := api.User{ID: 1, Username: "ana"}
	if failure := localCache.SaveSession(requestContext, "token", currentUser); failure != nil {
		test.Fatal(failure)
	}
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{{ID: 4, Type: api.ConversationDirect,
		Members: []api.Member{{UserID: 1}, {UserID: 2}}}}); failure != nil {
		test.Fatal(failure)
	}
	if _, failure := localCache.SyncCursor(requestContext, 4); failure != nil {
		test.Fatal(failure)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/api/conversations" {
			conversations, failure := localCache.ListConversations(requestContext)
			if failure != nil {
				http.Error(writer, failure.Error(), http.StatusInternalServerError)
				return
			}
			json.NewEncoder(writer).Encode(conversations)
			return
		}
		before, _ := strconv.ParseInt(request.URL.Query().Get("before"), 10, 64)
		page := []api.Message{}
		for sequence := int64(1); sequence <= serverLast; sequence++ {
			if before == 0 || sequence < before {
				page = append(page, api.Message{ID: 10 + sequence, ConversationID: 4, Sequence: sequence, SenderID: 2,
					ClientID: "m" + strconv.FormatInt(sequence, 10)})
			}
		}
		json.NewEncoder(writer).Encode(page)
	}))
	test.Cleanup(server.Close)
	userSession := &session{user: currentUser, cache: localCache, sessionContext: requestContext}
	userSession.queue = queue.New(localCache, func(api.Message) error { return nil }, queue.Options{})
	got := &emittedEvents{}
	app := &App{apiClient: api.NewClient(server.URL), session: userSession, emit: func(name string, data ...any) {
		var payload any
		if len(data) > 0 {
			payload = data[0]
		}
		got.mutex.Lock()
		got.values = append(got.values, emitted{name, payload})
		got.mutex.Unlock()
	}}
	return app, userSession, got
}

// waitFor espera cond ficar verdadeira (usada com o trabalho feito em goroutines).
func waitFor(test *testing.T, condition func() bool) {
	test.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			test.Fatal("condição não foi atingida a tempo")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func encodeJSON(test *testing.T, value any) json.RawMessage {
	test.Helper()
	data, failure := json.Marshal(value)
	if failure != nil {
		test.Fatal(failure)
	}
	return data
}

func TestHandleMessageNewSavesCountsAndAdvancesCursor(test *testing.T) {
	app, userSession, got := liveSession(test)
	message := api.Message{ID: 10, ConversationID: 4, Sequence: 1, SenderID: 2, ClientID: "x", Body: "oi"}
	app.handleMessageNew(userSession, encodeJSON(test, message))
	app.handleMessageNew(userSession, encodeJSON(test, message)) // repetida: não conta duas vezes

	conversation, _, _ := userSession.cache.GetConversation(userSession.sessionContext, 4)
	if conversation.UnreadCount != 1 || conversation.LastMessage == nil || conversation.LastMessage.Body != "oi" {
		test.Fatalf("conversa = %+v", conversation)
	}
	if cursor, _ := userSession.cache.SyncCursor(userSession.sessionContext, 4); cursor != 1 {
		test.Fatalf("cursor = %d", cursor)
	}
	recorded := got.snapshot()
	if len(recorded) != 4 || recorded[0].name != events.MessageNew || recorded[1].name != events.ConversationUpdated {
		test.Fatalf("eventos = %+v", recorded)
	}

}

func TestHandleMessageNewFillsGapThroughREST(test *testing.T) {
	app, userSession, _ := liveSessionWithServer(test, 3)
	app.handleMessageNew(userSession, encodeJSON(test, api.Message{ID: 11, ConversationID: 4, Sequence: 1, SenderID: 2, ClientID: "m1"}))
	// A 2 se perdeu: a 3 dispara a busca do trecho pelo REST.
	app.handleMessageNew(userSession, encodeJSON(test, api.Message{ID: 13, ConversationID: 4, Sequence: 3, SenderID: 2, ClientID: "m3"}))
	waitFor(test, func() bool {
		cursor, _ := userSession.cache.SyncCursor(userSession.sessionContext, 4)
		return cursor == 3
	})
	messages, _ := userSession.cache.ListMessages(userSession.sessionContext, 4, 0, 10)
	conversation, _, _ := userSession.cache.GetConversation(userSession.sessionContext, 4)
	if len(messages) != 3 || conversation.UnreadCount != 3 {
		test.Fatalf("mensagens = %d, não lidas = %d", len(messages), conversation.UnreadCount)
	}
}

func TestSyncFinishesOnlyForItsGeneration(test *testing.T) {
	app, userSession, _ := liveSession(test)
	userSession.syncActive, userSession.syncGeneration = true, 2
	app.finishSyncGeneration(userSession, 1) // prazo de uma sincronização antiga
	if !userSession.syncActive {
		test.Fatal("prazo antigo encerrou a sincronização atual")
	}
	app.finishSyncGeneration(userSession, 2)
	if userSession.syncActive {
		test.Fatal("prazo não encerrou a sincronização")
	}
}

func TestServerErrorKeepsTransientFailuresQueued(test *testing.T) {
	app, userSession, got := liveSession(test)
	for _, clientID := range []string{"a", "b"} {
		if failure := userSession.queue.Add(userSession.sessionContext, api.Message{ConversationID: 4, SenderID: 1, ClientID: clientID, Body: "oi"}); failure != nil {
			test.Fatal(failure)
		}
	}
	app.handleServerError(userSession, encodeJSON(test, map[string]string{"code": "internal_error", "message": "x", "client_id": "a"}))
	app.handleServerError(userSession, encodeJSON(test, map[string]string{"code": "not_a_member", "message": "you are not a member",
		"client_id": "b"}))
	pending, _ := userSession.cache.PendingSends(userSession.sessionContext)
	if len(pending) != 1 || pending[0].ClientID != "a" {
		test.Fatalf("fila = %+v", pending)
	}
	recorded := got.snapshot()
	if len(recorded) != 1 {
		test.Fatalf("eventos = %+v", recorded)
	}
	update := recorded[0].data.(events.MessageUpdatedPayload)
	if update.ClientID != "b" || update.Status != api.StatusFailed || update.Error != "Você não participa mais desta conversa." {
		test.Fatalf("message:updated = %+v", update)
	}
}

func TestHandleMessageNewDuringSyncIsBuffered(test *testing.T) {
	app, userSession, got := liveSession(test)
	userSession.syncActive = true
	app.handleMessageNew(userSession, encodeJSON(test, api.Message{ID: 10, ConversationID: 4, Sequence: 1, SenderID: 2, ClientID: "x"}))
	recorded := got.snapshot()
	if len(userSession.syncMessages) != 1 || len(recorded) != 0 {
		test.Fatalf("buffer = %d, eventos = %+v", len(userSession.syncMessages), recorded)
	}
}

func TestHandleMessageStatusEmitsConversationPosition(test *testing.T) {
	app, userSession, got := liveSession(test)
	if failure := userSession.cache.SaveMessages(userSession.sessionContext, []api.Message{
		{ID: 10, ConversationID: 4, Sequence: 1, SenderID: 1, ClientID: "a"},
		{ID: 11, ConversationID: 4, Sequence: 2, SenderID: 1, ClientID: "b"},
	}); failure != nil {
		test.Fatal(failure)
	}
	app.handleMessageStatus(userSession, encodeJSON(test, events.MessageStatusPayload{ConversationID: 4, UserID: 2, UpToSequence: 1,
		Status: api.StatusRead}))
	recorded := got.snapshot()
	if len(recorded) != 3 {
		test.Fatalf("eventos = %+v", recorded)
	}
	read := recorded[1].data.(events.MessageStatusPayload)
	if read.Status != api.StatusRead || read.UpToSequence != 1 {
		test.Fatalf("message:status = %+v", read)
	}
	message, _, _ := userSession.cache.GetMessage(userSession.sessionContext, "a")
	if message.Status != api.StatusRead {
		test.Fatalf("status = %s", message.Status)
	}
}

func TestMarkAsReadClearsUnread(test *testing.T) {
	app, userSession, _ := liveSession(test)
	app.handleMessageNew(userSession, encodeJSON(test, api.Message{ID: 10, ConversationID: 4, Sequence: 1, SenderID: 2, ClientID: "x"}))
	if failure := app.MarkAsRead(4, 1); failure != nil {
		test.Fatal(failure)
	}
	conversation, _, _ := userSession.cache.GetConversation(userSession.sessionContext, 4)
	if conversation.UnreadCount != 0 {
		test.Fatalf("não lidas = %d", conversation.UnreadCount)
	}
}

func TestConversationUpdatedAddsAndRemoves(test *testing.T) {
	app, userSession, got := liveSession(test)
	group := api.Conversation{ID: 9, Type: api.ConversationGroup, Name: "LP",
		Members: []api.Member{{UserID: 1}, {UserID: 2, Role: "admin"}}}
	app.handleConversationUpdated(userSession, encodeJSON(test, map[string]any{"conversation": group}))
	if _, found, _ := userSession.cache.GetConversation(userSession.sessionContext, 9); !found {
		test.Fatal("grupo novo não entrou no cache")
	}
	recorded := got.snapshot()
	if len(recorded) != 1 || recorded[0].name != events.ConversationUpdated {
		test.Fatalf("eventos = %+v", recorded)
	}

	// Sem o usuário entre os membros: ele foi removido.
	group.Members = []api.Member{{UserID: 2, Role: "admin"}}
	app.handleConversationUpdated(userSession, encodeJSON(test, map[string]any{"conversation": group}))
	if _, found, _ := userSession.cache.GetConversation(userSession.sessionContext, 9); found {
		test.Fatal("grupo continua no cache depois da remoção")
	}
	recorded = got.snapshot()
	last := recorded[len(recorded)-1]
	if last.name != events.ConversationRemoved {
		test.Fatalf("último evento = %+v", last)
	}
}
