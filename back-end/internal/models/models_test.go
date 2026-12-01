package models

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestUserJSONNeverExposesPasswordHash é o caso importante: um hash de
// senha vazado não tem volta, então conferimos que a saída serializada
// não o contém de jeito nenhum.
func TestUserJSONNeverExposesPasswordHash(test *testing.T) {
	user := User{
		ID:           1,
		Username:     "gabriel",
		DisplayName:  "Gabriel",
		PasswordHash: "$2a$10$super-secret-hash",
		CreatedAt:    time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}

	encoded, failure := json.Marshal(user)
	if failure != nil {
		test.Fatalf("Marshal() failed: %v", failure)
	}

	if strings.Contains(string(encoded), "super-secret-hash") {
		test.Fatalf("password hash leaked into JSON: %s", encoded)
	}
	// O campo precisa estar ausente, não apenas vazio.
	if strings.Contains(string(encoded), "password_hash") {
		test.Fatalf("password_hash key present in JSON: %s", encoded)
	}
}

// TestJSONFieldNames trava o contrato de transmissão. Toda chave aqui
// também é nome de coluna em migrations/0001_initial.sql, que é o sentido
// da convenção de nomes: um só nome do SQL ao JavaScript.
func TestJSONFieldNames(test *testing.T) {
	message := Message{
		ID:             7,
		ConversationID: 3,
		Sequence:       42,
		SenderID:       1,
		ClientID:       "abc-123",
		Body:           "hello",
		CreatedAt:      time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}

	encoded, failure := json.Marshal(message)
	if failure != nil {
		test.Fatalf("Marshal() failed: %v", failure)
	}

	var got map[string]any
	if failure := json.Unmarshal(encoded, &got); failure != nil {
		test.Fatalf("Unmarshal() failed: %v", failure)
	}

	want := []string{
		"id", "conversation_id", "sequence", "sender_id",
		"client_id", "body", "created_at",
	}
	for _, key := range want {
		if _, found := got[key]; !found {
			test.Errorf("missing JSON key %q in %s", key, encoded)
		}
	}
	if len(got) != len(want) {
		test.Errorf("unexpected key count: got %d, want %d (%s)", len(got), len(want), encoded)
	}
}

// TestConversationOmitsEmptyName confere o comportamento de omitempty: uma
// conversa individual não tem nome, e o cliente não deve receber um campo
// null que precise tratar como caso especial.
func TestConversationOmitsEmptyName(test *testing.T) {
	conversation := Conversation{
		ID:        1,
		Type:      ConversationDirect,
		CreatedBy: 1,
		CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}

	encoded, failure := json.Marshal(conversation)
	if failure != nil {
		test.Fatalf("Marshal() failed: %v", failure)
	}
	if strings.Contains(string(encoded), `"name"`) {
		test.Errorf("empty name should be omitted, got: %s", encoded)
	}
}

// TestConstantValues fixa as strings gravadas no banco. Mudar uma delas em
// silêncio é uma migração de dados, então o teste torna isso visível.
func TestConstantValues(test *testing.T) {
	cases := map[string]string{
		"direct":    ConversationDirect,
		"group":     ConversationGroup,
		"admin":     RoleAdmin,
		"member":    RoleMember,
		"pending":   StatusPending,
		"sent":      StatusSent,
		"delivered": StatusDelivered,
		"read":      StatusRead,
		"failed":    StatusFailed,
	}
	for want, got := range cases {
		if got != want {
			test.Errorf("constant = %q, want %q", got, want)
		}
	}
}
