package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
)

// newTestStore devolve um Store sobre um banco novo já migrado.
func newTestStore(test *testing.T) *Store {
	test.Helper()

	handle := newTestDB(test)
	if failure := Migrate(context.Background(), handle); failure != nil {
		test.Fatalf("Migrate() failed: %v", failure)
	}

	return NewStore(handle)
}

// mustCreateUser cadastra um usuário, falhando o teste em caso de erro.
func mustCreateUser(test *testing.T, store *Store, username string) models.User {
	test.Helper()

	user, failure := store.CreateUser(context.Background(), username, "Display "+username, "hash-"+username)
	if failure != nil {
		test.Fatalf("CreateUser(%q) failed: %v", username, failure)
	}
	return user
}

// mustCreateDirect cria uma conversa individual entre dois usuários.
func mustCreateDirect(test *testing.T, store *Store, firstUser, secondUser models.User) models.Conversation {
	test.Helper()

	conversation, failure := store.CreateConversation(context.Background(),
		models.ConversationDirect, "", firstUser.ID, []int64{firstUser.ID, secondUser.ID}, nil)
	if failure != nil {
		test.Fatalf("CreateConversation(direct) failed: %v", failure)
	}
	return conversation
}

// mustCreateGroup cria uma conversa em grupo cujo dono é owner.
func mustCreateGroup(test *testing.T, store *Store, owner models.User, name string, members []int64) models.Conversation {
	test.Helper()

	roles := map[int64]string{owner.ID: models.RoleAdmin}
	memberIDs := append([]int64{owner.ID}, members...)

	conversation, failure := store.CreateConversation(context.Background(),
		models.ConversationGroup, name, owner.ID, memberIDs, roles)
	if failure != nil {
		test.Fatalf("CreateConversation(group) failed: %v", failure)
	}
	return conversation
}

func TestCreateUserAndLookup(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	created := mustCreateUser(test, store, "gabriel")

	byID, failure := store.GetUserByID(requestContext, created.ID)
	if failure != nil {
		test.Fatalf("GetUserByID() failed: %v", failure)
	}
	if got, want := byID.Username, "gabriel"; got != want {
		test.Errorf("username: got %q, want %q", got, want)
	}
	if got, want := byID.PasswordHash, "hash-gabriel"; got != want {
		test.Errorf("password hash: got %q, want %q", got, want)
	}

	byName, failure := store.GetUserByUsername(requestContext, "gabriel")
	if failure != nil {
		test.Fatalf("GetUserByUsername() failed: %v", failure)
	}
	if byName.ID != created.ID {
		test.Errorf("id: got %d, want %d", byName.ID, created.ID)
	}
}

func TestGetUserNotFound(test *testing.T) {
	store := newTestStore(test)

	if _, failure := store.GetUserByID(context.Background(), 999); !errors.Is(failure, ErrNotFound) {
		test.Errorf("GetUserByID(missing) error = %v, want ErrNotFound", failure)
	}
}

// TestCreateUserRejectsDuplicateUsername prova que a restrição UNIQUE é a
// proteção real, e não um SELECT prévio sujeito a corrida.
func TestCreateUserRejectsDuplicateUsername(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	mustCreateUser(test, store, "gabriel")

	_, failure := store.CreateUser(requestContext, "gabriel", "Other", "hash")
	if !errors.Is(failure, ErrConflict) {
		test.Errorf("duplicate username error = %v, want ErrConflict", failure)
	}
}

func TestSearchUsersExcludesCallerAndMatchesSubstring(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	currentUser := mustCreateUser(test, store, "gabriel")
	mustCreateUser(test, store, "gabriela")
	mustCreateUser(test, store, "carlos")

	users, failure := store.SearchUsers(requestContext, "gabri", currentUser.ID, 20)
	if failure != nil {
		test.Fatalf("SearchUsers() failed: %v", failure)
	}

	if got, want := len(users), 1; got != want {
		test.Fatalf("result count: got %d, want %d", got, want)
	}
	if got, want := users[0].Username, "gabriela"; got != want {
		test.Errorf("username: got %q, want %q", got, want)
	}
}

// TestSearchUsersEscapesWildcards é o caso interessante: o termo vem do
// usuário, então um % isolado precisa casar com um sinal de porcentagem
// literal em vez de com todas as linhas.
func TestSearchUsersEscapesWildcards(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	currentUser := mustCreateUser(test, store, "gabriel")
	mustCreateUser(test, store, "carlos")
	mustCreateUser(test, store, "100%real")

	users, failure := store.SearchUsers(requestContext, "%", currentUser.ID, 20)
	if failure != nil {
		test.Fatalf("SearchUsers() failed: %v", failure)
	}

	if got, want := len(users), 1; got != want {
		test.Fatalf("wildcard term matched %d users, want %d (escaping failed)", got, want)
	}
	if got, want := users[0].Username, "100%real"; got != want {
		test.Errorf("username: got %q, want %q", got, want)
	}
}

func TestCreateDirectConversationAndFindIt(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	firstUser := mustCreateUser(test, store, "alice")
	secondUser := mustCreateUser(test, store, "bob")

	created := mustCreateDirect(test, store, firstUser, secondUser)

	found, failure := store.GetDirectConversation(requestContext, firstUser.ID, secondUser.ID)
	if failure != nil {
		test.Fatalf("GetDirectConversation() failed: %v", failure)
	}
	if found.ID != created.ID {
		test.Errorf("conversation id: got %d, want %d", found.ID, created.ID)
	}

	// A busca precisa ser simétrica: de qualquer lado é a mesma conversa.
	reversed, failure := store.GetDirectConversation(requestContext, secondUser.ID, firstUser.ID)
	if failure != nil {
		test.Fatalf("GetDirectConversation(reversed) failed: %v", failure)
	}
	if reversed.ID != created.ID {
		test.Errorf("reversed lookup id: got %d, want %d", reversed.ID, created.ID)
	}
}

// TestGetDirectConversationIgnoresGroups protege a regra COUNT(*) = 2: um
// grupo com as mesmas duas pessoas não pode ser confundido com a conversa
// privada delas.
func TestGetDirectConversationIgnoresGroups(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	firstUser := mustCreateUser(test, store, "alice")
	secondUser := mustCreateUser(test, store, "bob")

	mustCreateGroup(test, store, firstUser, "team", []int64{secondUser.ID})

	if _, failure := store.GetDirectConversation(requestContext, firstUser.ID, secondUser.ID); !errors.Is(failure, ErrNotFound) {
		test.Errorf("GetDirectConversation() error = %v, want ErrNotFound", failure)
	}
}

func TestCreateConversationRollsBackOnMissingMember(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	firstUser := mustCreateUser(test, store, "alice")

	_, failure := store.CreateConversation(requestContext, models.ConversationGroup, "ghosts",
		firstUser.ID, []int64{firstUser.ID, 4242}, map[int64]string{firstUser.ID: models.RoleAdmin})
	if failure == nil {
		test.Fatal("expected an error for a non-existent member")
	}

	// A transação que falhou não pode deixar nada para trás.
	var count int
	if failure := store.Database().QueryRowContext(requestContext, `SELECT COUNT(*) FROM conversations`).Scan(&count); failure != nil {
		test.Fatalf("count conversations: %v", failure)
	}
	if got, want := count, 0; got != want {
		test.Errorf("conversations after rollback: got %d, want %d", got, want)
	}
}

func TestMembershipAndRoles(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	owner := mustCreateUser(test, store, "owner")
	member := mustCreateUser(test, store, "member")
	outsider := mustCreateUser(test, store, "outsider")

	group := mustCreateGroup(test, store, owner, "team", []int64{member.ID})

	isMember, failure := store.IsMember(requestContext, group.ID, member.ID)
	if failure != nil {
		test.Fatalf("IsMember() failed: %v", failure)
	}
	if !isMember {
		test.Error("member should be a member of the group")
	}

	isMember, failure = store.IsMember(requestContext, group.ID, outsider.ID)
	if failure != nil {
		test.Fatalf("IsMember() failed: %v", failure)
	}
	if isMember {
		test.Error("outsider must not be a member of the group")
	}

	role, failure := store.GetMemberRole(requestContext, group.ID, owner.ID)
	if failure != nil {
		test.Fatalf("GetMemberRole() failed: %v", failure)
	}
	if got, want := role, models.RoleAdmin; got != want {
		test.Errorf("owner role: got %q, want %q", got, want)
	}

	if _, failure := store.GetMemberRole(requestContext, group.ID, outsider.ID); !errors.Is(failure, ErrNotFound) {
		test.Errorf("GetMemberRole(outsider) error = %v, want ErrNotFound", failure)
	}
}

// TestAddMembersIsIdempotent cobre o caso de reconexão: a mesma requisição
// chegando duas vezes não pode falhar.
func TestAddMembersIsIdempotent(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	owner := mustCreateUser(test, store, "owner")
	late := mustCreateUser(test, store, "late")
	group := mustCreateGroup(test, store, owner, "team", nil)

	for index := 0; index < 2; index++ {
		if failure := store.AddMembers(requestContext, group.ID, []int64{late.ID}); failure != nil {
			test.Fatalf("AddMembers() attempt %d failed: %v", index+1, failure)
		}
	}

	members, failure := store.ListMembers(requestContext, group.ID)
	if failure != nil {
		test.Fatalf("ListMembers() failed: %v", failure)
	}
	if got, want := len(members), 2; got != want {
		test.Errorf("member count: got %d, want %d", got, want)
	}
}

func TestRemoveMember(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	owner := mustCreateUser(test, store, "owner")
	member := mustCreateUser(test, store, "member")
	group := mustCreateGroup(test, store, owner, "team", []int64{member.ID})

	if failure := store.RemoveMember(requestContext, group.ID, member.ID); failure != nil {
		test.Fatalf("RemoveMember() failed: %v", failure)
	}

	if failure := store.RemoveMember(requestContext, group.ID, member.ID); !errors.Is(failure, ErrNotFound) {
		test.Errorf("second RemoveMember() error = %v, want ErrNotFound", failure)
	}
}

func TestListContacts(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	alice := mustCreateUser(test, store, "alice")
	bob := mustCreateUser(test, store, "bob")
	carol := mustCreateUser(test, store, "carol")
	stranger := mustCreateUser(test, store, "stranger")

	mustCreateDirect(test, store, alice, bob)
	mustCreateGroup(test, store, alice, "team", []int64{carol.ID})

	contacts, failure := store.ListContacts(requestContext, alice.ID)
	if failure != nil {
		test.Fatalf("ListContacts() failed: %v", failure)
	}

	found := make(map[int64]bool, len(contacts))
	for _, contactID := range contacts {
		found[contactID] = true
	}

	if !found[bob.ID] || !found[carol.ID] {
		test.Errorf("contacts should include bob and carol, got %v", contacts)
	}
	if found[stranger.ID] {
		test.Error("stranger must not be a contact")
	}
	if found[alice.ID] {
		test.Error("the user must not be their own contact")
	}
}

func TestUnreadCountAndReadWatermark(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	alice := mustCreateUser(test, store, "alice")
	bob := mustCreateUser(test, store, "bob")
	conversation := mustCreateDirect(test, store, alice, bob)

	inserted, failure := store.InsertMessages(requestContext, []models.Message{
		newMessage(conversation.ID, 1, alice.ID, "c1", "one"),
		newMessage(conversation.ID, 2, alice.ID, "c2", "two"),
		newMessage(conversation.ID, 3, alice.ID, "c3", "three"),
	})
	if failure != nil {
		test.Fatalf("InsertMessages() failed: %v", failure)
	}
	if got, want := len(inserted), 3; got != want {
		test.Fatalf("inserted: got %d, want %d", got, want)
	}
	// As linhas devolvidas precisam trazer os IDs atribuídos pelo banco.
	for _, message := range inserted {
		if message.ID == 0 {
			test.Errorf("stored message %q has no ID", message.ClientID)
		}
	}

	unreadFor := func(userID int64) int {
		test.Helper()
		conversations, failure := store.ListUserConversations(requestContext, userID)
		if failure != nil {
			test.Fatalf("ListUserConversations() failed: %v", failure)
		}
		for _, conversation := range conversations {
			if conversation.ID == conversation.ID {
				return conversation.UnreadCount
			}
		}
		test.Fatalf("conversation %d not found for user %d", conversation.ID, userID)
		return 0
	}

	if got, want := unreadFor(bob.ID), 3; got != want {
		test.Errorf("unread before reading: got %d, want %d", got, want)
	}
	// As mensagens do próprio remetente nunca contam como não lidas para ele.
	if got, want := unreadFor(alice.ID), 0; got != want {
		test.Errorf("unread for the sender: got %d, want %d", got, want)
	}

	if failure := store.MarkRead(requestContext, conversation.ID, bob.ID, 2); failure != nil {
		test.Fatalf("MarkRead() failed: %v", failure)
	}

	if got, want := unreadFor(bob.ID), 1; got != want {
		test.Errorf("unread after reading up to 2: got %d, want %d", got, want)
	}
}

// TestMarkDeliveredIsMonotonic prova que uma confirmação fora de ordem não
// move a marca para trás.
func TestMarkDeliveredIsMonotonic(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	alice := mustCreateUser(test, store, "alice")
	bob := mustCreateUser(test, store, "bob")
	conversation := mustCreateDirect(test, store, alice, bob)

	if failure := store.MarkDelivered(requestContext, conversation.ID, bob.ID, 10); failure != nil {
		test.Fatalf("MarkDelivered(10) failed: %v", failure)
	}
	if failure := store.MarkDelivered(requestContext, conversation.ID, bob.ID, 5); failure != nil {
		test.Fatalf("MarkDelivered(5) failed: %v", failure)
	}

	members, failure := store.ListMembers(requestContext, conversation.ID)
	if failure != nil {
		test.Fatalf("ListMembers() failed: %v", failure)
	}
	for _, member := range members {
		if member.UserID != bob.ID {
			continue
		}
		if got, want := member.LastDelivered, int64(10); got != want {
			test.Errorf("last_delivered: got %d, want %d (watermark moved backwards)", got, want)
		}
	}
}

// TestMarkReadAlsoAdvancesDelivered documenta que ler implica entrega, algo
// de que o cliente depende para os seus ícones de confirmação.
func TestMarkReadAlsoAdvancesDelivered(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	alice := mustCreateUser(test, store, "alice")
	bob := mustCreateUser(test, store, "bob")
	conversation := mustCreateDirect(test, store, alice, bob)

	if failure := store.MarkRead(requestContext, conversation.ID, bob.ID, 7); failure != nil {
		test.Fatalf("MarkRead() failed: %v", failure)
	}

	members, failure := store.ListMembers(requestContext, conversation.ID)
	if failure != nil {
		test.Fatalf("ListMembers() failed: %v", failure)
	}
	for _, member := range members {
		if member.UserID != bob.ID {
			continue
		}
		if got, want := member.LastRead, int64(7); got != want {
			test.Errorf("last_read: got %d, want %d", got, want)
		}
		if got, want := member.LastDelivered, int64(7); got != want {
			test.Errorf("last_delivered: got %d, want %d", got, want)
		}
	}
}

// TestInsertMessagesDeduplicatesByClientID é a garantia de que depende
// todo o fluxo de reenvio após reconexão.
func TestInsertMessagesDeduplicatesByClientID(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	alice := mustCreateUser(test, store, "alice")
	bob := mustCreateUser(test, store, "bob")
	conversation := mustCreateDirect(test, store, alice, bob)

	message := newMessage(conversation.ID, 1, alice.ID, "same-client-id", "hello")

	inserted, failure := store.InsertMessages(requestContext, []models.Message{message})
	if failure != nil {
		test.Fatalf("first InsertMessages() failed: %v", failure)
	}
	if got, want := len(inserted), 1; got != want {
		test.Fatalf("first insert: got %d, want %d", got, want)
	}

	inserted, failure = store.InsertMessages(requestContext, []models.Message{message})
	if failure != nil {
		test.Fatalf("second InsertMessages() failed: %v", failure)
	}
	if got, want := len(inserted), 0; got != want {
		test.Errorf("duplicate insert: got %d, want %d", got, want)
	}

	var count int
	if failure := store.Database().QueryRowContext(requestContext,
		`SELECT COUNT(*) FROM messages WHERE conversation_id = ?`, conversation.ID).Scan(&count); failure != nil {
		test.Fatalf("count messages: %v", failure)
	}
	if got, want := count, 1; got != want {
		test.Errorf("stored messages: got %d, want %d", got, want)
	}
}

func TestListMessagesPagination(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	alice := mustCreateUser(test, store, "alice")
	bob := mustCreateUser(test, store, "bob")
	conversation := mustCreateDirect(test, store, alice, bob)

	batch := make([]models.Message, 0, 10)
	for index := 1; index <= 10; index++ {
		batch = append(batch, newMessage(conversation.ID, int64(index), alice.ID,
			fmt.Sprintf("client-%d", index), fmt.Sprintf("msg %d", index)))
	}
	if _, failure := store.InsertMessages(requestContext, batch); failure != nil {
		test.Fatalf("InsertMessages() failed: %v", failure)
	}

	// Página mais nova: sem cursor, então as três últimas por sequence.
	page, failure := store.ListMessages(requestContext, conversation.ID, 0, 3)
	if failure != nil {
		test.Fatalf("ListMessages() failed: %v", failure)
	}
	if got, want := len(page), 3; got != want {
		test.Fatalf("page size: got %d, want %d", got, want)
	}
	// A ordem crescente é o contrato para a tela de chat.
	if got, want := page[0].Sequence, int64(8); got != want {
		test.Errorf("first sequence: got %d, want %d", got, want)
	}
	if got, want := page[2].Sequence, int64(10); got != want {
		test.Errorf("last sequence: got %d, want %d", got, want)
	}

	// Página mais antiga: estritamente antes da sequence 8.
	older, failure := store.ListMessages(requestContext, conversation.ID, 8, 3)
	if failure != nil {
		test.Fatalf("ListMessages(before) failed: %v", failure)
	}
	if got, want := len(older), 3; got != want {
		test.Fatalf("older page size: got %d, want %d", got, want)
	}
	if got, want := older[2].Sequence, int64(7); got != want {
		test.Errorf("older last sequence: got %d, want %d", got, want)
	}
}

func TestListMessagesAfter(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	alice := mustCreateUser(test, store, "alice")
	bob := mustCreateUser(test, store, "bob")
	conversation := mustCreateDirect(test, store, alice, bob)

	batch := make([]models.Message, 0, 5)
	for index := 1; index <= 5; index++ {
		batch = append(batch, newMessage(conversation.ID, int64(index), alice.ID,
			fmt.Sprintf("client-%d", index), "body"))
	}
	if _, failure := store.InsertMessages(requestContext, batch); failure != nil {
		test.Fatalf("InsertMessages() failed: %v", failure)
	}

	missed, failure := store.ListMessagesAfter(requestContext, conversation.ID, 3, 100)
	if failure != nil {
		test.Fatalf("ListMessagesAfter() failed: %v", failure)
	}
	if got, want := len(missed), 2; got != want {
		test.Fatalf("missed count: got %d, want %d", got, want)
	}
	if got, want := missed[0].Sequence, int64(4); got != want {
		test.Errorf("first missed sequence: got %d, want %d", got, want)
	}
}

// TestLastSequenceTracksInserts cobre o hub inicializando seu contador a
// partir do banco depois de reiniciar.
func TestLastSequenceTracksInserts(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	alice := mustCreateUser(test, store, "alice")
	bob := mustCreateUser(test, store, "bob")
	conversation := mustCreateDirect(test, store, alice, bob)

	sequence, failure := store.LastSequence(requestContext, conversation.ID)
	if failure != nil {
		test.Fatalf("LastSequence() failed: %v", failure)
	}
	if got, want := sequence, int64(0); got != want {
		test.Errorf("initial last_sequence: got %d, want %d", got, want)
	}

	if _, failure := store.InsertMessages(requestContext, []models.Message{
		newMessage(conversation.ID, 1, alice.ID, "c1", "one"),
		newMessage(conversation.ID, 2, alice.ID, "c2", "two"),
	}); failure != nil {
		test.Fatalf("InsertMessages() failed: %v", failure)
	}

	sequence, failure = store.LastSequence(requestContext, conversation.ID)
	if failure != nil {
		test.Fatalf("LastSequence() failed: %v", failure)
	}
	if got, want := sequence, int64(2); got != want {
		test.Errorf("last_sequence: got %d, want %d", got, want)
	}
}

// TestStatusUpdateFromNonMemberIsNotFound protege o caminho de
// autorização: uma gravação de status de alguém de fora da conversa
// precisa ser informada.
func TestStatusUpdateFromNonMemberIsNotFound(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	alice := mustCreateUser(test, store, "alice")
	bob := mustCreateUser(test, store, "bob")
	outsider := mustCreateUser(test, store, "outsider")
	conversation := mustCreateDirect(test, store, alice, bob)

	if failure := store.MarkRead(requestContext, conversation.ID, outsider.ID, 1); !errors.Is(failure, ErrNotFound) {
		test.Errorf("MarkRead(outsider) error = %v, want ErrNotFound", failure)
	}
}

// newMessage monta uma mensagem com horário em UTC, para que os testes
// nunca dependam do relógio local.
func newMessage(conversationID, sequence, senderID int64, clientID, body string) models.Message {
	return models.Message{
		ConversationID: conversationID,
		Sequence:       sequence,
		SenderID:       senderID,
		ClientID:       clientID,
		Body:           body,
		CreatedAt:      time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
}

// TestStoreAgainstSharedMemoryDatabase é um teste rápido da variante em
// memória, já que algumas restrições se comportam diferente sem WAL.
func TestStoreAgainstSharedMemoryDatabase(test *testing.T) {
	handle, failure := sql.Open("sqlite", "file::memory:?cache=shared&_pragma=foreign_keys(ON)")
	if failure != nil {
		test.Fatalf("open in-memory database: %v", failure)
	}
	defer handle.Close()
	handle.SetMaxOpenConns(1)

	if failure := Migrate(context.Background(), handle); failure != nil {
		test.Fatalf("Migrate() failed: %v", failure)
	}

	store := NewStore(handle)
	user, failure := store.CreateUser(context.Background(), "memory", "Memory", "hash")
	if failure != nil {
		test.Fatalf("CreateUser() failed: %v", failure)
	}
	if user.ID == 0 {
		test.Error("expected a non-zero user id")
	}
}

// TestListUserConversationsLastMessageAndActivityOrder cobre as duas
// promessas da lista de conversas: cada item traz sua última mensagem, e a
// conversa com atividade mais recente vem primeiro, independentemente de
// quantas mensagens cada uma tem.
func TestListUserConversationsLastMessageAndActivityOrder(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	alice := mustCreateUser(test, store, "alice")
	bob := mustCreateUser(test, store, "bob")
	carol := mustCreateUser(test, store, "carol")

	busy := mustCreateDirect(test, store, alice, bob)     // muitas mensagens antigas
	recent := mustCreateDirect(test, store, alice, carol) // uma mensagem nova
	empty := mustCreateGroup(test, store, alice, "empty", []int64{bob.ID})

	base := time.Now().UTC().Add(time.Hour)
	withOffset := func(message models.Message, offset time.Duration) models.Message {
		message.CreatedAt = base.Add(offset)
		return message
	}

	if _, failure := store.InsertMessages(requestContext, []models.Message{
		withOffset(newMessage(busy.ID, 1, bob.ID, "b1", "old one"), 1*time.Second),
		withOffset(newMessage(busy.ID, 2, bob.ID, "b2", "old two"), 2*time.Second),
		withOffset(newMessage(busy.ID, 3, bob.ID, "b3", "old three"), 3*time.Second),
		withOffset(newMessage(recent.ID, 1, carol.ID, "c1", "newest"), 10*time.Second),
	}); failure != nil {
		test.Fatalf("InsertMessages() failed: %v", failure)
	}

	conversations, failure := store.ListUserConversations(requestContext, alice.ID)
	if failure != nil {
		test.Fatalf("ListUserConversations() failed: %v", failure)
	}
	if got, want := len(conversations), 3; got != want {
		test.Fatalf("conversation count: got %d, want %d", got, want)
	}

	// recent tem a mensagem mais nova, busy as mais antigas, e o grupo
	// vazio só o horário de criação, que é anterior às duas.
	order := []int64{conversations[0].ID, conversations[1].ID, conversations[2].ID}
	if want := []int64{recent.ID, busy.ID, empty.ID}; fmt.Sprint(order) != fmt.Sprint(want) {
		test.Errorf("order: got %v, want %v (recent, busy, empty)", order, want)
	}

	last := conversations[1].LastMessage
	if last == nil {
		test.Fatal("busy conversation has no last_message")
	}
	if last.Sequence != 3 || last.Body != "old three" || last.ID == 0 {
		test.Errorf("busy last_message: got seq=%d body=%q id=%d, want seq=3 body=\"old three\" id>0",
			last.Sequence, last.Body, last.ID)
	}
	if !last.CreatedAt.Equal(base.Add(3 * time.Second)) {
		test.Errorf("busy last_message created_at: got %v, want %v", last.CreatedAt, base.Add(3*time.Second))
	}

	if conversations[2].LastMessage != nil {
		test.Errorf("empty conversation should have no last_message, got %+v", conversations[2].LastMessage)
	}
}

// TestApplyReceiptsBatch cobre a gravação em lote das marcas: ela é
// monotônica, ler implica entrega, e um membro que já saiu é pulado sem
// derrubar o lote.
func TestApplyReceiptsBatch(test *testing.T) {
	requestContext := context.Background()
	store := newTestStore(test)

	alice := mustCreateUser(test, store, "alice")
	bob := mustCreateUser(test, store, "bob")
	carol := mustCreateUser(test, store, "carol")
	group := mustCreateGroup(test, store, alice, "team", []int64{bob.ID, carol.ID})

	if failure := store.MarkDelivered(requestContext, group.ID, bob.ID, 10); failure != nil {
		test.Fatalf("MarkDelivered() failed: %v", failure)
	}
	if failure := store.RemoveMember(requestContext, group.ID, carol.ID); failure != nil {
		test.Fatalf("RemoveMember() failed: %v", failure)
	}

	failure := store.ApplyReceipts(requestContext, []Receipt{
		{ConversationID: group.ID, UserID: bob.ID, Delivered: 4},           // mais antiga: ignorada
		{ConversationID: group.ID, UserID: alice.ID, Read: 7},              // leitura implica entrega
		{ConversationID: group.ID, UserID: carol.ID, Delivered: 3},         // não é mais membro
		{ConversationID: group.ID, UserID: bob.ID, Delivered: 12, Read: 2}, // avança as duas
	})
	if failure != nil {
		test.Fatalf("ApplyReceipts() failed: %v", failure)
	}

	members, failure := store.ListMembers(requestContext, group.ID)
	if failure != nil {
		test.Fatalf("ListMembers() failed: %v", failure)
	}

	want := map[int64][2]int64{alice.ID: {7, 7}, bob.ID: {12, 2}}
	for _, member := range members {
		expected := want[member.UserID]
		if member.LastDelivered != expected[0] || member.LastRead != expected[1] {
			test.Errorf("user %d: got delivered=%d read=%d, want delivered=%d read=%d",
				member.UserID, member.LastDelivered, member.LastRead, expected[0], expected[1])
		}
	}
}
