package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/cache"
)

func TestNewEmptyConversationRefreshesPresence(test *testing.T) {
	requestContext := context.Background()
	localCache, failure := cache.Open(filepath.Join(test.TempDir(), "cliente.db"))
	if failure != nil {
		test.Fatal(failure)
	}
	test.Cleanup(func() { localCache.Close() })

	conversation := api.Conversation{ID: 42, Type: api.ConversationDirect,
		Members: []api.Member{{UserID: 1}, {UserID: 2}}}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		fresh := conversation
		fresh.Members = []api.Member{{UserID: 1}, {UserID: 2, Online: true}}
		json.NewEncoder(writer).Encode([]api.Conversation{fresh})
	}))
	test.Cleanup(server.Close)

	userSession := &session{user: api.User{ID: 1}, cache: localCache, sessionContext: requestContext}
	app := &App{apiClient: api.NewClient(server.URL), session: userSession, emit: func(string, ...any) {}}
	app.handleConversationUpdated(userSession, encodeJSON(test, map[string]any{"conversation": conversation}))

	waitFor(test, func() bool {
		saved, found, failure := localCache.GetConversation(requestContext, 42)
		if failure != nil || !found {
			return false
		}
		for _, member := range saved.Members {
			if member.UserID == 2 {
				return member.Online
			}
		}
		return false
	})
}

func TestExistingGroupRefreshesNewMemberPresence(test *testing.T) {
	requestContext := context.Background()
	localCache, failure := cache.Open(filepath.Join(test.TempDir(), "cliente.db"))
	if failure != nil {
		test.Fatal(failure)
	}
	test.Cleanup(func() { localCache.Close() })

	group := api.Conversation{ID: 42, Type: api.ConversationGroup, Name: "grupo",
		Members: []api.Member{{UserID: 1}, {UserID: 2}}}
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{group}); failure != nil {
		test.Fatal(failure)
	}
	updated := group
	updated.Members = append([]api.Member{}, group.Members...)
	updated.Members = append(updated.Members, api.Member{UserID: 3})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		fresh := updated
		fresh.Members = append([]api.Member{}, updated.Members...)
		fresh.Members[2].Online = true
		json.NewEncoder(writer).Encode([]api.Conversation{fresh})
	}))
	test.Cleanup(server.Close)

	userSession := &session{user: api.User{ID: 1}, cache: localCache, sessionContext: requestContext}
	app := &App{apiClient: api.NewClient(server.URL), session: userSession, emit: func(string, ...any) {}}
	app.handleConversationUpdated(userSession, encodeJSON(test, map[string]any{"conversation": updated}))
	waitFor(test, func() bool {
		saved, found, failure := localCache.GetConversation(requestContext, 42)
		return failure == nil && found && len(saved.Members) == 3 && saved.Members[2].Online
	})
}

func TestRefreshConversationsRetriesAfterLiveUpdate(test *testing.T) {
	requestContext := context.Background()
	localCache, failure := cache.Open(filepath.Join(test.TempDir(), "cliente.db"))
	if failure != nil {
		test.Fatal(failure)
	}
	test.Cleanup(func() { localCache.Close() })
	staleConversation := api.Conversation{ID: 1, Type: api.ConversationDirect,
		Members: []api.Member{{UserID: 1}, {UserID: 2}}}
	newConversation := api.Conversation{ID: 2, Type: api.ConversationGroup, Name: "novo",
		Members: []api.Member{{UserID: 1}, {UserID: 3}}}
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{staleConversation}); failure != nil {
		test.Fatal(failure)
	}

	var calls atomic.Int32
	message := api.Message{ID: 10, ConversationID: 1, Sequence: 1, SenderID: 2,
		ClientID: "nova", Body: "oi", CreatedAt: time.Now()}
	release := make(chan struct{})
	var releaseOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if calls.Add(1) == 1 {
			<-release // a primeira resposta representa a lista antes do evento
			json.NewEncoder(writer).Encode([]api.Conversation{staleConversation})
			return
		}
		fresh := staleConversation
		fresh.Members = []api.Member{{UserID: 1}, {UserID: 2, Online: true}}
		fresh.LastSequence = 1
		fresh.UnreadCount = 1
		fresh.LastMessage = &message
		json.NewEncoder(writer).Encode([]api.Conversation{fresh, newConversation})
	}))
	test.Cleanup(server.Close)
	test.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	userSession := &session{user: api.User{ID: 1}, cache: localCache, sessionContext: requestContext}
	app := &App{apiClient: api.NewClient(server.URL), session: userSession, emit: func(string, ...any) {}}
	cached, failure := localCache.ListConversations(requestContext)
	if failure != nil {
		test.Fatal(failure)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		app.refreshConversations(userSession, cached)
	}()
	waitFor(test, func() bool { return calls.Load() == 1 })
	if _, failure := localCache.ApplyConversationUpdate(requestContext, newConversation); failure != nil {
		test.Fatal(failure)
	}
	if failure := localCache.SetPresence(requestContext, 2, true); failure != nil {
		test.Fatal(failure)
	}
	if _, failure := localCache.SaveReceived(requestContext, []api.Message{message}, 1); failure != nil {
		test.Fatal(failure)
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		test.Fatal("atualização REST não terminou")
	}
	if calls.Load() != 2 {
		test.Fatalf("requisições REST = %d, esperado 2", calls.Load())
	}
	if _, found, failure := localCache.GetConversation(requestContext, 2); failure != nil || !found {
		test.Fatalf("a conversa nova foi apagada: presente=%v erro=%v", found, failure)
	}
	saved, _, failure := localCache.GetConversation(requestContext, 1)
	if failure != nil || !saved.Members[1].Online || saved.UnreadCount != 1 {
		test.Fatalf("presença ou não lidas regrediram: conversa=%+v erro=%v", saved, failure)
	}
}
