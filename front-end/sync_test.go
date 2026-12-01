package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/cache"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/events"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/queue"
)

func TestFetchMessagesSinceUsesPagesAndFindsGaps(test *testing.T) {
	missing := int64(0)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests++
		before, _ := strconv.ParseInt(request.URL.Query().Get("before"), 10, 64)
		var page []api.Message
		for sequence := int64(625); sequence >= 1 && len(page) < pageSize; sequence-- {
			if sequence == missing || (before > 0 && sequence >= before) {
				continue
			}
			page = append(page, api.Message{ID: sequence, ConversationID: 1, Sequence: sequence,
				SenderID: 2, ClientID: strconv.FormatInt(sequence, 10)})
		}
		for left, right := 0, len(page)-1; left < right; left, right = left+1, right-1 {
			page[left], page[right] = page[right], page[left]
		}
		json.NewEncoder(writer).Encode(page)
	}))
	defer server.Close()
	app := &App{apiClient: api.NewClient(server.URL)}
	userSession := &session{sessionContext: context.Background()}

	got, failure := app.fetchMessagesSince(userSession, 1, 2, 625)
	if failure != nil || len(got) != 623 || got[0].Sequence != 3 || got[len(got)-1].Sequence != 625 {
		test.Fatalf("histórico = %d mensagens, erro = %v", len(got), failure)
	}
	if requests < 13 {
		test.Fatalf("paginação usou só %d requisições", requests)
	}

	missing = 561
	_, failure = app.fetchMessagesSince(userSession, 1, 2, 625)
	if failure == nil || !strings.Contains(failure.Error(), "561") {
		test.Fatalf("esperava detectar a sequência 561 ausente; erro = %v", failure)
	}
}

func TestCompleteSyncStoresOfflineMessagesAndAdvancesCursor(test *testing.T) {
	requestContext := context.Background()
	localCache, failure := cache.Open(filepath.Join(test.TempDir(), "cliente.db"))
	if failure != nil {
		test.Fatal(failure)
	}
	defer localCache.Close()
	first := api.Message{ID: 1, ConversationID: 1, Sequence: 1, SenderID: 2, ClientID: "1", Body: "um"}
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{{ID: 1, Type: api.ConversationDirect,
		LastSequence: 1, LastMessage: &first}}); failure != nil {
		test.Fatal(failure)
	}
	if _, failure := localCache.SyncCursor(requestContext, 1); failure != nil {
		test.Fatal(failure)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/api/conversations" {
			json.NewEncoder(writer).Encode([]api.Conversation{{ID: 1, Type: api.ConversationDirect, LastSequence: 3}})
			return
		}
		json.NewEncoder(writer).Encode([]api.Message{
			first,
			{ID: 2, ConversationID: 1, Sequence: 2, SenderID: 2, ClientID: "2", Body: "dois"},
			{ID: 3, ConversationID: 1, Sequence: 3, SenderID: 2, ClientID: "3", Body: "tres"},
		})
	}))
	defer server.Close()
	userSession := &session{sessionContext: requestContext, cache: localCache, syncGeneration: 1}
	userSession.queue = queue.New(localCache, func(api.Message) error { return nil }, queue.Options{})
	var synced int
	app := &App{apiClient: api.NewClient(server.URL), session: userSession, emit: func(name string, data ...any) {
		if name == events.MessagesSynced {
			synced = len(data[0].(events.MessagesSyncedPayload).Messages)
		}
	}}
	app.completeSync(userSession, 1, map[int64]int64{1: 1}, []api.Message{{
		ID: 2, ConversationID: 1, Sequence: 2, SenderID: 2, ClientID: "2", Body: "dois",
	}})
	got, failure := localCache.ListMessages(requestContext, 1, 0, 10)
	if failure != nil || len(got) != 3 || synced != 2 {
		test.Fatalf("mensagens = %+v, evento = %d, erro = %v", got, synced, failure)
	}
	cursor, failure := localCache.SyncCursor(requestContext, 1)
	if failure != nil || cursor != 3 {
		test.Fatalf("cursor = %d, erro = %v", cursor, failure)
	}
}

func TestCompleteSyncRetriesStaleListBeforeAdvancingCursor(test *testing.T) {
	requestContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	localCache, failure := cache.Open(filepath.Join(test.TempDir(), "cliente.db"))
	if failure != nil {
		test.Fatal(failure)
	}
	test.Cleanup(func() { localCache.Close() })
	first := api.Message{ID: 1, ConversationID: 1, Sequence: 1, SenderID: 2, ClientID: "1", Body: "um"}
	base := api.Conversation{ID: 1, Type: api.ConversationDirect, LastSequence: 1,
		LastMessage: &first, Members: []api.Member{{UserID: 1}, {UserID: 2}}}
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{base}); failure != nil {
		test.Fatal(failure)
	}
	if failure := localCache.SaveSyncCursor(requestContext, 1, 1); failure != nil {
		test.Fatal(failure)
	}
	remoteMessage := api.Message{ID: 4, ConversationID: 2, Sequence: 1,
		SenderID: 3, ClientID: "4", Body: "novo"}
	remote := api.Conversation{ID: 2, Type: api.ConversationDirect, LastSequence: 1,
		UnreadCount: 1, LastMessage: &remoteMessage,
		Members: []api.Member{{UserID: 1}, {UserID: 3, Online: true}}}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/api/conversations" {
			if calls.Add(1) <= 3 {
				// Um evento WebSocket durante cada GET torna a resposta velha.
				localCache.SetPresence(requestContext, 2, true)
			}
			fresh := base
			fresh.LastSequence = 3
			fresh.UnreadCount = 2
			fresh.Members = []api.Member{{UserID: 1}, {UserID: 2, Online: true}}
			json.NewEncoder(writer).Encode([]api.Conversation{fresh, remote})
			return
		}
		if request.URL.Path == "/api/conversations/2/messages" {
			json.NewEncoder(writer).Encode([]api.Message{remoteMessage})
			return
		}
		json.NewEncoder(writer).Encode([]api.Message{
			first,
			{ID: 2, ConversationID: 1, Sequence: 2, SenderID: 2, ClientID: "2", Body: "dois"},
			{ID: 3, ConversationID: 1, Sequence: 3, SenderID: 2, ClientID: "3", Body: "tres"},
		})
	}))
	test.Cleanup(server.Close)
	userSession := &session{sessionContext: requestContext, cache: localCache, user: api.User{ID: 1}, syncGeneration: 1}
	userSession.queue = queue.New(localCache, func(api.Message) error { return nil }, queue.Options{})
	app := &App{apiClient: api.NewClient(server.URL), session: userSession, emit: func(string, ...any) {}}
	app.completeSync(userSession, 1, map[int64]int64{1: 1}, nil)
	cursor, failure := localCache.SyncCursor(requestContext, 1)
	if failure != nil || cursor != 1 || calls.Load() != 3 {
		test.Fatalf("antes da nova tentativa: cursor=%d buscas=%d erro=%v", cursor, calls.Load(), failure)
	}
	if _, exists, failure := localCache.GetConversation(requestContext, 2); failure != nil || exists {
		test.Fatalf("conversa remota aplicada antes da lista estável: presente=%v erro=%v", exists, failure)
	}
	waitFor(test, func() bool {
		cursor, failure := localCache.SyncCursor(requestContext, 1)
		if failure != nil || cursor != 3 {
			return false
		}
		conversation, found, failure := localCache.GetConversation(requestContext, 1)
		if failure != nil || !found || conversation.UnreadCount != 2 || !conversation.Members[1].Online {
			return false
		}
		messages, failure := localCache.ListMessages(requestContext, 1, 0, 10)
		if failure != nil || len(messages) != 3 {
			return false
		}
		remoteSaved, exists, failure := localCache.GetConversation(requestContext, 2)
		if failure != nil || !exists || remoteSaved.UnreadCount != 1 {
			return false
		}
		remoteCursor, failure := localCache.SyncCursor(requestContext, 2)
		if failure != nil || remoteCursor != 1 {
			return false
		}
		remoteMessages, failure := localCache.ListMessages(requestContext, 2, 0, 10)
		return failure == nil && len(remoteMessages) == 1 && calls.Load() == 4
	})
}

func TestCompleteSyncKeepsCursorWhenRESTHistoryHasGap(test *testing.T) {
	requestContext := context.Background()
	localCache, failure := cache.Open(filepath.Join(test.TempDir(), "cliente.db"))
	if failure != nil {
		test.Fatal(failure)
	}
	defer localCache.Close()
	first := api.Message{ID: 1, ConversationID: 1, Sequence: 1, SenderID: 2, ClientID: "1"}
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{{ID: 1, Type: api.ConversationDirect,
		LastSequence: 1, LastMessage: &first}}); failure != nil {
		test.Fatal(failure)
	}
	if _, failure := localCache.SyncCursor(requestContext, 1); failure != nil {
		test.Fatal(failure)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/api/conversations" {
			json.NewEncoder(writer).Encode([]api.Conversation{{ID: 1, Type: api.ConversationDirect, LastSequence: 3}})
			return
		}
		json.NewEncoder(writer).Encode([]api.Message{first, {
			ID: 3, ConversationID: 1, Sequence: 3, SenderID: 2, ClientID: "3",
		}})
	}))
	defer server.Close()
	userSession := &session{sessionContext: requestContext, cache: localCache, syncGeneration: 1}
	userSession.queue = queue.New(localCache, func(api.Message) error { return nil }, queue.Options{})
	app := &App{apiClient: api.NewClient(server.URL), session: userSession, emit: func(string, ...any) {}}
	app.completeSync(userSession, 1, map[int64]int64{1: 1}, nil)
	cursor, failure := localCache.SyncCursor(requestContext, 1)
	if failure != nil || cursor != 1 {
		test.Fatalf("cursor após lacuna = %d, erro = %v; queria manter 1", cursor, failure)
	}
}
