package cache

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
)

func openWithSession(test *testing.T) *Cache {
	test.Helper()
	localCache, failure := Open(filepath.Join(test.TempDir(), "cliente.db"))
	if failure != nil {
		test.Fatal(failure)
	}
	test.Cleanup(func() { localCache.Close() })
	if failure := localCache.SaveSession(context.Background(), "token", api.User{ID: 1, Username: "ana"}); failure != nil {
		test.Fatal(failure)
	}
	return localCache
}

func statuses(test *testing.T, localCache *Cache, conversationID int64) map[int64]string {
	test.Helper()
	messages, failure := localCache.ListMessages(context.Background(), conversationID, 0, 100)
	if failure != nil {
		test.Fatal(failure)
	}
	got := make(map[int64]string)
	for _, message := range messages {
		got[message.Sequence] = message.Status
	}
	return got
}

func TestApplyReceiptInGroupWaitsForAllMembers(test *testing.T) {
	requestContext := context.Background()
	localCache := openWithSession(test)
	group := api.Conversation{ID: 5, Type: api.ConversationGroup, Members: []api.Member{
		{UserID: 1, Username: "ana"}, {UserID: 2, Username: "bruno"}, {UserID: 3, Username: "carla"},
	}}
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{group}); failure != nil {
		test.Fatal(failure)
	}
	if failure := localCache.SaveMessages(requestContext, []api.Message{
		{ID: 1, ConversationID: 5, Sequence: 1, SenderID: 1, ClientID: "a"},
		{ID: 2, ConversationID: 5, Sequence: 2, SenderID: 1, ClientID: "b"},
		{ID: 3, ConversationID: 5, Sequence: 3, SenderID: 2, ClientID: "c"},
	}); failure != nil {
		test.Fatal(failure)
	}

	receipts, failure := localCache.ApplyReceipt(requestContext, 5, 2, 2, api.StatusRead)
	if failure != nil || receipts.Delivered != 0 || receipts.Read != 0 {
		test.Fatalf("receipts = %+v, erro = %v", receipts, failure)
	}
	if got := statuses(test, localCache, 5); got[1] != api.StatusSent || got[2] != api.StatusSent {
		test.Fatalf("status antes de todos confirmarem = %v", got)
	}

	receipts, failure = localCache.ApplyReceipt(requestContext, 5, 3, 1, api.StatusDelivered)
	if failure != nil || receipts.Delivered != 1 || receipts.Read != 0 {
		test.Fatalf("receipts = %+v, erro = %v", receipts, failure)
	}
	receipts, failure = localCache.ApplyReceipt(requestContext, 5, 3, 2, api.StatusRead)
	if failure != nil || receipts.Delivered != 2 || receipts.Read != 2 {
		test.Fatalf("receipts = %+v, erro = %v", receipts, failure)
	}
	got := statuses(test, localCache, 5)
	if got[1] != api.StatusRead || got[2] != api.StatusRead || got[3] != api.StatusSent {
		test.Fatalf("status = %v", got)
	}

	// Uma confirmação atrasada não faz a posição voltar.
	if receipts, failure = localCache.ApplyReceipt(requestContext, 5, 3, 1, api.StatusDelivered); failure != nil || receipts.Read != 2 {
		test.Fatalf("receipts = %+v, erro = %v", receipts, failure)
	}
}

func TestHistoryGetsStatusFromMemberPositions(test *testing.T) {
	requestContext := context.Background()
	localCache := openWithSession(test)
	conversation := api.Conversation{ID: 7, Type: api.ConversationDirect, Members: []api.Member{
		{UserID: 1}, {UserID: 2, LastDelivered: 2, LastRead: 1},
	}}
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{conversation}); failure != nil {
		test.Fatal(failure)
	}
	if failure := localCache.SaveMessages(requestContext, []api.Message{
		{ID: 1, ConversationID: 7, Sequence: 1, SenderID: 1, ClientID: "a"},
		{ID: 2, ConversationID: 7, Sequence: 2, SenderID: 1, ClientID: "b"},
		{ID: 3, ConversationID: 7, Sequence: 3, SenderID: 1, ClientID: "c"},
	}); failure != nil {
		test.Fatal(failure)
	}
	got := statuses(test, localCache, 7)
	if got[1] != api.StatusRead || got[2] != api.StatusDelivered || got[3] != api.StatusSent {
		test.Fatalf("status = %v", got)
	}
}

func TestMarkReadRecountsUnread(test *testing.T) {
	requestContext := context.Background()
	localCache := openWithSession(test)
	conversation := api.Conversation{ID: 9, Type: api.ConversationDirect, UnreadCount: 3,
		Members: []api.Member{{UserID: 1}, {UserID: 2}}}
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{conversation}); failure != nil {
		test.Fatal(failure)
	}
	if failure := localCache.SaveMessages(requestContext, []api.Message{
		{ID: 1, ConversationID: 9, Sequence: 1, SenderID: 2, ClientID: "a"},
		{ID: 2, ConversationID: 9, Sequence: 2, SenderID: 1, ClientID: "b"},
		{ID: 3, ConversationID: 9, Sequence: 3, SenderID: 2, ClientID: "c"},
	}); failure != nil {
		test.Fatal(failure)
	}
	if failure := localCache.MarkRead(requestContext, 9, 1, 2); failure != nil {
		test.Fatal(failure)
	}
	saved, _, _ := localCache.GetConversation(requestContext, 9)
	if saved.UnreadCount != 1 {
		test.Fatalf("não lidas = %d, quero 1", saved.UnreadCount)
	}
	// A 4 é nova e de outro membro; a 3 repetida não conta de novo.
	fresh, failure := localCache.SaveReceived(requestContext, []api.Message{
		{ID: 3, ConversationID: 9, Sequence: 3, SenderID: 2, ClientID: "c"},
		{ID: 4, ConversationID: 9, Sequence: 4, SenderID: 2, ClientID: "d"},
	}, 1)
	if failure != nil || fresh != 1 {
		test.Fatalf("novas = %d, erro = %v", fresh, failure)
	}
	saved, _, _ = localCache.GetConversation(requestContext, 9)
	if saved.UnreadCount != 2 {
		test.Fatalf("não lidas = %d, quero 2", saved.UnreadCount)
	}
	if failure := localCache.MarkRead(requestContext, 9, 1, 4); failure != nil {
		test.Fatal(failure)
	}
	saved, _, _ = localCache.GetConversation(requestContext, 9)
	if saved.UnreadCount != 0 {
		test.Fatalf("não lidas = %d, quero 0", saved.UnreadCount)
	}
}

func TestSetPresenceUpdatesEveryConversation(test *testing.T) {
	requestContext := context.Background()
	localCache := openWithSession(test)
	if failure := localCache.SaveConversations(requestContext, []api.Conversation{
		{ID: 1, Type: api.ConversationDirect, Members: []api.Member{{UserID: 1}, {UserID: 2}}},
		{ID: 2, Type: api.ConversationGroup, Members: []api.Member{{UserID: 1}, {UserID: 2}, {UserID: 3}}},
	}); failure != nil {
		test.Fatal(failure)
	}
	if failure := localCache.SetPresence(requestContext, 2, true); failure != nil {
		test.Fatal(failure)
	}
	conversations, _ := localCache.ListConversations(requestContext)
	for _, conversation := range conversations {
		for _, member := range conversation.Members {
			if member.Online != (member.UserID == 2) {
				test.Fatalf("conversa %d membro %d online = %v", conversation.ID, member.UserID, member.Online)
			}
		}
	}
}
