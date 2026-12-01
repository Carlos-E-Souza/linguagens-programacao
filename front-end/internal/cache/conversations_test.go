package cache

import (
	"context"
	"testing"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
)

func TestApplyConversationUpdateKeepsUnreadAndPresence(test *testing.T) {
	requestContext := context.Background()
	localCache := openWithSession(test)
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{
		{ID: 1, Type: api.ConversationDirect, UnreadCount: 4, Members: []api.Member{{UserID: 1}, {UserID: 2, Online: true}}},
	}); failure != nil {
		test.Fatal(failure)
	}

	// Grupo novo: o evento não traz presença, mas o usuário 2 já é conhecido como online.
	existed, failure := localCache.ApplyConversationUpdate(requestContext, api.Conversation{ID: 2, Type: api.ConversationGroup, Name: "LP",
		LastSequence: 7, Members: []api.Member{{UserID: 1, Role: "admin"}, {UserID: 2}, {UserID: 3}}})
	if failure != nil || existed {
		test.Fatalf("existed = %v, erro = %v", existed, failure)
	}
	group, found, _ := localCache.GetConversation(requestContext, 2)
	if !found || group.Name != "LP" || len(group.Members) != 3 {
		test.Fatalf("grupo = %+v", group)
	}
	for _, member := range group.Members {
		if member.Online != (member.UserID == 2) {
			test.Fatalf("membro %d online = %v", member.UserID, member.Online)
		}
	}
	if cursor, _ := localCache.SyncCursor(requestContext, 2); cursor != 7 {
		test.Fatalf("cursor do grupo novo = %d, quero 7", cursor)
	}

	// Conversa existente: membros mudam, não lidas ficam.
	existed, failure = localCache.ApplyConversationUpdate(requestContext, api.Conversation{ID: 1, Type: api.ConversationDirect,
		Members: []api.Member{{UserID: 1}, {UserID: 2}}})
	if failure != nil || !existed {
		test.Fatalf("existed = %v, erro = %v", existed, failure)
	}
	direct, _, _ := localCache.GetConversation(requestContext, 1)
	if direct.UnreadCount != 4 {
		test.Fatalf("não lidas = %d, quero 4", direct.UnreadCount)
	}
}

func TestDeleteConversationDropsMessagesAndQueue(test *testing.T) {
	requestContext := context.Background()
	localCache := openWithSession(test)
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{{ID: 1, Type: api.ConversationGroup,
		Members: []api.Member{{UserID: 1}, {UserID: 2}}}}); failure != nil {
		test.Fatal(failure)
	}
	if failure := localCache.EnqueueSend(requestContext, api.Message{ConversationID: 1, SenderID: 1, ClientID: "a", Body: "oi"}); failure != nil {
		test.Fatal(failure)
	}
	if failure := localCache.DeleteConversation(requestContext, 1); failure != nil {
		test.Fatal(failure)
	}
	if _, found, _ := localCache.GetConversation(requestContext, 1); found {
		test.Fatal("conversa continua no cache")
	}
	pending, _ := localCache.PendingSends(requestContext)
	messages, _ := localCache.ListMessages(requestContext, 1, 0, 10)
	if len(pending) != 0 || len(messages) != 0 {
		test.Fatalf("fila = %d, mensagens = %d", len(pending), len(messages))
	}
}
