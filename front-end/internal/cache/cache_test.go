package cache

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
)

func openTest(test *testing.T) *Cache {
	test.Helper()
	localCache, failure := Open(filepath.Join(test.TempDir(), "teste.db"))
	if failure != nil {
		test.Fatal(failure)
	}
	test.Cleanup(func() { localCache.Close() })
	return localCache
}

var base = time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)

func newTestMessage(conversationID, sequence, senderID int64, clientID string) api.Message {
	return api.Message{
		ID: sequence * 10, ConversationID: conversationID, Sequence: sequence, SenderID: senderID, ClientID: clientID,
		Body: "msg " + clientID, CreatedAt: base.Add(time.Duration(sequence) * time.Minute),
	}
}

func TestSessionRoundTripAndClear(test *testing.T) {
	requestContext := context.Background()
	path := filepath.Join(test.TempDir(), "ana.db")
	localCache, failure := Open(path)
	if failure != nil {
		test.Fatal(failure)
	}
	user := api.User{ID: 1, Username: "ana", DisplayName: "Ana"}
	if failure := localCache.SaveSession(requestContext, "tok", user); failure != nil {
		test.Fatal(failure)
	}
	localCache.Close()

	// Reabrir o banco mantém a sessão.
	localCache, failure = Open(path)
	if failure != nil {
		test.Fatal(failure)
	}
	defer localCache.Close()
	token, got, found, failure := localCache.LoadSession(requestContext)
	if failure != nil || !found || token != "tok" || got != user {
		test.Fatalf("sessão = %q %+v %v %v", token, got, found, failure)
	}

	if failure := localCache.ClearSession(requestContext); failure != nil {
		test.Fatal(failure)
	}
	if _, _, found, _ := localCache.LoadSession(requestContext); found {
		test.Fatal("sessão deveria ter sido apagada")
	}
}

func TestConversationsOrderedByActivityWithMembersAndLastMessage(test *testing.T) {
	requestContext := context.Background()
	localCache := openTest(test)
	last := newTestMessage(1, 3, 2, "c")
	failure := localCache.SaveConversations(requestContext, []api.Conversation{
		{ID: 1, Type: api.ConversationDirect, CreatedAt: base, LastSequence: 3, LastMessage: &last,
			Members: []api.Member{{UserID: 1, DisplayName: "Ana"}, {UserID: 2, DisplayName: "Bruno", Online: true}}},
		{ID: 2, Type: api.ConversationGroup, Name: "Equipe", CreatedAt: base.Add(time.Hour)},
	})
	if failure != nil {
		test.Fatal(failure)
	}

	got, failure := localCache.ListConversations(requestContext)
	if failure != nil {
		test.Fatal(failure)
	}
	if len(got) != 2 || got[0].ID != 2 || got[1].ID != 1 {
		test.Fatalf("ordem inesperada: %+v", got)
	}
	if len(got[1].Members) != 2 || !got[1].Members[1].Online {
		test.Errorf("membros = %+v", got[1].Members)
	}
	if got[1].LastMessage == nil || got[1].LastMessage.ClientID != "c" {
		test.Errorf("última mensagem = %+v", got[1].LastMessage)
	}

	// Uma mensagem nova em 1 a coloca no topo.
	if failure := localCache.SaveMessages(requestContext, []api.Message{newTestMessage(1, 90, 2, "d")}); failure != nil {
		test.Fatal(failure)
	}
	got, _ = localCache.ListConversations(requestContext)
	if got[0].ID != 1 || got[0].LastSequence != 90 {
		test.Fatalf("conversa 1 deveria estar no topo com sequência 90: %+v", got[0])
	}
}

func TestReplaceConversationsRemovesMissing(test *testing.T) {
	requestContext := context.Background()
	localCache := openTest(test)
	localCache.SaveConversations(requestContext, []api.Conversation{{ID: 1, Type: "direct"}, {ID: 2, Type: "group"}})
	localCache.SaveMessages(requestContext, []api.Message{newTestMessage(2, 1, 1, "a")})

	removed, failure := localCache.ReplaceConversations(requestContext, []api.Conversation{{ID: 1, Type: "direct"}})
	if failure != nil {
		test.Fatal(failure)
	}
	if len(removed) != 1 || removed[0] != 2 {
		test.Fatalf("removidas = %v", removed)
	}
	if messages, _ := localCache.ListMessages(requestContext, 2, 0, 10); len(messages) != 0 {
		test.Errorf("mensagens da conversa removida deveriam sumir: %+v", messages)
	}
}

func TestMessagesPaginationAndPendingAtEnd(test *testing.T) {
	requestContext := context.Background()
	localCache := openTest(test)
	localCache.SaveConversations(requestContext, []api.Conversation{{ID: 1, Type: "direct"}})
	var messages []api.Message
	for sequence := int64(1); sequence <= 5; sequence++ {
		messages = append(messages, newTestMessage(1, sequence, 2, string(rune('a'+sequence))))
	}
	pending := api.Message{ConversationID: 1, SenderID: 1, ClientID: "p", Body: "pendente",
		CreatedAt: base, Status: api.StatusPending}
	messages = append(messages, pending)
	if failure := localCache.SaveMessages(requestContext, messages); failure != nil {
		test.Fatal(failure)
	}

	latest, _ := localCache.ListMessages(requestContext, 1, 0, 3)
	if len(latest) != 3 || latest[0].Sequence != 4 || latest[1].Sequence != 5 || latest[2].ClientID != "p" {
		test.Fatalf("mais recentes = %+v", latest)
	}
	older, _ := localCache.ListMessages(requestContext, 1, 4, 10)
	if len(older) != 3 || older[0].Sequence != 1 || older[2].Sequence != 3 {
		test.Fatalf("página anterior = %+v", older)
	}
	if sequence, _ := localCache.LastSequence(requestContext, 1); sequence != 5 {
		test.Errorf("LastSequence = %d", sequence)
	}
}

func TestUpsertByClientIDCompletesPendingWithoutDuplicates(test *testing.T) {
	requestContext := context.Background()
	localCache := openTest(test)
	localCache.SaveConversations(requestContext, []api.Conversation{{ID: 1, Type: "direct"}})
	pending := api.Message{ConversationID: 1, SenderID: 1, ClientID: "x", Body: "oi", CreatedAt: base,
		Status: api.StatusPending}
	localCache.SaveMessages(requestContext, []api.Message{pending})

	// O ACK/histórico traz id e sequência para o mesmo client_id.
	acked := pending
	acked.ID, acked.Sequence, acked.Status = 99, 7, api.StatusSent
	localCache.SaveMessages(requestContext, []api.Message{acked})
	localCache.UpdateStatus(requestContext, "x", api.StatusRead)

	// Rever a mensagem no histórico (status sent) não pode rebaixar "read".
	localCache.SaveMessages(requestContext, []api.Message{acked})

	got, _ := localCache.ListMessages(requestContext, 1, 0, 10)
	if len(got) != 1 {
		test.Fatalf("esperava 1 mensagem, veio %d: %+v", len(got), got)
	}
	if got[0].ID != 99 || got[0].Sequence != 7 || got[0].Status != api.StatusRead {
		test.Errorf("mensagem = %+v", got[0])
	}
}

func TestLastUserFile(test *testing.T) {
	directory := test.TempDir()
	if username, failure := LoadLastUser(directory); failure != nil || username != "" {
		test.Fatalf("sem arquivo: %q %v", username, failure)
	}
	SaveLastUser(directory, "ana")
	if username, _ := LoadLastUser(directory); username != "ana" {
		test.Fatalf("último usuário = %q", username)
	}
	ClearLastUser(directory)
	if username, _ := LoadLastUser(directory); username != "" {
		test.Fatalf("deveria estar vazio: %q", username)
	}
	if got := PathFor(directory, "../Ana"); got != filepath.Join(directory, "___ana.db") {
		test.Errorf("PathFor não sanitizou: %s", got)
	}
}

func TestAckMessageAndRetryAfterFailure(test *testing.T) {
	requestContext := context.Background()
	localCache := openTest(test)
	localCache.SaveConversations(requestContext, []api.Conversation{{ID: 1, Type: "direct", CreatedAt: base}})
	message := api.Message{ClientID: "x", ConversationID: 1, SenderID: 1, Body: "oi", CreatedAt: base}
	if failure := localCache.EnqueueSend(requestContext, message); failure != nil {
		test.Fatal(failure)
	}

	acked, found, failure := localCache.AckMessage(requestContext, "x", 99, 4, base.Add(time.Minute))
	if failure != nil || !found {
		test.Fatalf("AckMessage = %v %v", found, failure)
	}
	if acked.ID != 99 || acked.Sequence != 4 || acked.Status != api.StatusSent || !acked.CreatedAt.Equal(base.Add(time.Minute)) {
		test.Fatalf("mensagem após ACK = %+v", acked)
	}
	if conversation, _, _ := localCache.GetConversation(requestContext, 1); conversation.LastSequence != 4 {
		test.Errorf("last_sequence = %d", conversation.LastSequence)
	}
	if _, found, _ := localCache.AckMessage(requestContext, "inexistente", 1, 1, base); found {
		test.Error("ACK de mensagem desconhecida não deveria afetar nada")
	}

	// Falha e nova tentativa: volta para pending e para a fila.
	localCache.UpdateStatus(requestContext, "y", api.StatusFailed)
	failed := api.Message{ClientID: "y", ConversationID: 1, SenderID: 1, Body: "de novo", CreatedAt: base}
	localCache.EnqueueSend(requestContext, failed)
	localCache.RemoveSend(requestContext, "y")
	localCache.UpdateStatus(requestContext, "y", api.StatusFailed)
	if failure := localCache.EnqueueSend(requestContext, failed); failure != nil {
		test.Fatal(failure)
	}
	got, _, _ := localCache.GetMessage(requestContext, "y")
	pending, _ := localCache.PendingSends(requestContext)
	if got.Status != api.StatusPending || len(pending) != 2 || pending[1].ClientID != "y" {
		test.Fatalf("após nova tentativa: status %s, fila %+v", got.Status, pending)
	}
}
