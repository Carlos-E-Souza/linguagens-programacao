//go:build e2e

// Teste de ponta a ponta contra o back-end real: vários App (a mesma camada Go usada pela janela) conversam pelo
// servidor, sem a interface. Roda só com a tag e2e e com o servidor no ar:
//
//	cd back-end && DEV_MODE=true DATABASE_PATH=/tmp/e2e.db SERVER_ADDRESS=:18080 go run ./cmd/server
//	cd front-end && E2E_SERVER_URL=http://localhost:18080 go test -tags 'webkit2_41 e2e' -run E2E -v .
package main

import (
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/events"
)

const e2eWait = 10 * time.Second

// e2eClient é um App com os eventos gravados para o teste esperar por eles.
type e2eClient struct {
	test *testing.T
	app  *App
	user api.User

	mutex  sync.Mutex
	events []emitted
	signal chan struct{}
}

func newE2EClient(test *testing.T) *e2eClient {
	client := &e2eClient{test: test, app: NewApp(), signal: make(chan struct{}, 1)}
	client.app.emit = func(name string, data ...any) {
		var payload any
		if len(data) > 0 {
			payload = data[0]
		}
		client.mutex.Lock()
		client.events = append(client.events, emitted{name, payload})
		client.mutex.Unlock()
		select {
		case client.signal <- struct{}{}:
		default:
		}
	}
	test.Cleanup(client.app.Logout)
	return client
}

// waitFor espera um evento com o nome dado que satisfaça match, olhando também os que já chegaram.
func (client *e2eClient) waitFor(name string, match func(any) bool) any {
	client.test.Helper()
	deadline := time.After(e2eWait)
	seen := 0
	for {
		client.mutex.Lock()
		pending := client.events[seen:]
		seen = len(client.events)
		client.mutex.Unlock()
		for _, event := range pending {
			if event.name == name && (match == nil || match(event.data)) {
				return event.data
			}
		}
		select {
		case <-client.signal:
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			client.test.Fatalf("%s: evento %s não chegou", client.user.Username, name)
		}
	}
}

// waitUntil espera cond ficar verdadeira.
func (client *e2eClient) waitUntil(what string, cond func() bool) {
	client.test.Helper()
	deadline := time.Now().Add(e2eWait)
	for !cond() {
		if time.Now().After(deadline) {
			client.test.Fatalf("%s: %s não aconteceu", client.user.Username, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (client *e2eClient) login(username string) {
	client.test.Helper()
	user, failure := client.app.Login(username, "senha1234")
	if failure != nil {
		client.test.Fatalf("login %s: %v", username, failure)
	}
	client.user = user
	client.waitUntil("conectar e sincronizar", func() bool {
		userSession := client.app.current()
		if userSession == nil || client.app.ConnectionState() != events.StateConnected {
			return false
		}
		userSession.syncMutex.Lock()
		defer userSession.syncMutex.Unlock()
		return !userSession.syncActive
	})
}

func (client *e2eClient) conversation(conversationID int64) (api.Conversation, bool) {
	userSession := client.app.current()
	if userSession == nil {
		return api.Conversation{}, false
	}
	conversation, found, _ := userSession.cache.GetConversation(userSession.sessionContext, conversationID)
	return conversation, found
}

func TestE2EConversationFlow(test *testing.T) {
	server := os.Getenv("E2E_SERVER_URL")
	if server == "" {
		test.Skip("defina E2E_SERVER_URL com o endereço do back-end")
	}
	test.Setenv("SERVER_URL", server)
	test.Setenv("XDG_CONFIG_HOME", test.TempDir())
	suffix := fmt.Sprint(time.Now().UnixNano() % 1_000_000)
	names := map[string]string{"alice": "alice_" + suffix, "bruno": "bruno_" + suffix, "carla": "carla_" + suffix}

	alice, bruno, carla := newE2EClient(test), newE2EClient(test), newE2EClient(test)
	for key, client := range map[string]*e2eClient{"alice": alice, "bruno": bruno, "carla": carla} {
		if _, failure := client.app.Register(names[key], key, "senha1234"); failure != nil {
			test.Fatalf("cadastro %s: %v", key, failure)
		}
	}
	alice.login(names["alice"])
	bruno.login(names["bruno"])

	// Busca e conversa individual criada pela interface; o outro lado recebe conversation.updated.
	searchResults, failure := alice.app.SearchUsers(names["bruno"])
	if failure != nil || len(searchResults) != 1 || !searchResults[0].Online {
		test.Fatalf("busca = %+v, erro = %v", searchResults, failure)
	}
	direct, failure := alice.app.CreateDirectConversation(searchResults[0].ID)
	if failure != nil {
		test.Fatalf("criar conversa: %v", failure)
	}
	bruno.waitFor(events.ConversationUpdated, func(data any) bool { return data.(api.Conversation).ID == direct.ID })

	// Envio, ACK, entrega e leitura.
	sent, failure := alice.app.SendMessage(direct.ID, "oi, bruno")
	if failure != nil {
		test.Fatalf("enviar: %v", failure)
	}
	ack := alice.waitFor(events.MessageUpdated, func(data any) bool {
		return data.(events.MessageUpdatedPayload).ClientID == sent.ClientID
	}).(events.MessageUpdatedPayload)
	// O ACK espera a gravação no banco; a confirmação de entrega do bruno pode chegar antes e o status já vir
	// como delivered.
	if (ack.Status != api.StatusSent && ack.Status != api.StatusDelivered) || ack.Sequence == 0 {
		test.Fatalf("ACK = %+v", ack)
	}
	bruno.waitFor(events.MessageNew, func(data any) bool { return data.(api.Message).ClientID == sent.ClientID })
	alice.waitFor(events.MessageStatus, func(data any) bool {
		statusPayload := data.(events.MessageStatusPayload)
		return statusPayload.Status == api.StatusDelivered && statusPayload.UpToSequence >= ack.Sequence
	})
	if conversation, _ := bruno.conversation(direct.ID); conversation.UnreadCount != 1 {
		test.Fatalf("não lidas do bruno = %d", conversation.UnreadCount)
	}
	if failure := bruno.app.MarkAsRead(direct.ID, ack.Sequence); failure != nil {
		test.Fatal(failure)
	}
	alice.waitFor(events.MessageStatus, func(data any) bool {
		statusPayload := data.(events.MessageStatusPayload)
		return statusPayload.Status == api.StatusRead && statusPayload.UpToSequence >= ack.Sequence
	})

	// Presença e envio com o destinatário offline: chega na sincronização ao entrar de novo.
	bruno.app.Logout()
	alice.waitFor(events.Presence, func(data any) bool {
		presencePayload := data.(events.PresencePayload)
		return presencePayload.UserID == bruno.user.ID && !presencePayload.Online
	})
	offline, failure := alice.app.SendMessage(direct.ID, "você estava fora")
	if failure != nil {
		test.Fatal(failure)
	}
	alice.waitFor(events.MessageUpdated, func(data any) bool {
		return data.(events.MessageUpdatedPayload).ClientID == offline.ClientID
	})
	bruno.login(names["bruno"])
	alice.waitFor(events.Presence, func(data any) bool {
		presencePayload := data.(events.PresencePayload)
		return presencePayload.UserID == bruno.user.ID && presencePayload.Online
	})
	history, failure := bruno.app.LoadMessages(direct.ID, 0)
	if failure != nil || len(history) != 2 || history[1].ClientID != offline.ClientID {
		test.Fatalf("histórico do bruno = %+v, erro = %v", history, failure)
	}
	if conversation, _ := bruno.conversation(direct.ID); conversation.UnreadCount != 1 {
		test.Fatalf("não lidas do bruno depois de voltar = %d", conversation.UnreadCount)
	}
	// Mensagens próprias não contam como não lidas, nem depois de atualizar pelo REST.
	if _, failure := alice.app.ListConversations(); failure != nil {
		test.Fatal(failure)
	}
	alice.waitUntil("lista atualizada", func() bool {
		conversation, found := alice.conversation(direct.ID)
		return found && conversation.UnreadCount == 0
	})

	// Grupo: criação, mensagem, permissões, remoção e saída.
	carla.login(names["carla"])
	group, failure := alice.app.CreateGroup("Projeto de LP", []int64{bruno.user.ID})
	if failure != nil {
		test.Fatalf("criar grupo: %v", failure)
	}
	bruno.waitFor(events.ConversationUpdated, func(data any) bool { return data.(api.Conversation).ID == group.ID })
	if failure := alice.app.AddMembers(group.ID, []int64{carla.user.ID}); failure != nil {
		test.Fatalf("adicionar: %v", failure)
	}
	carla.waitFor(events.ConversationUpdated, func(data any) bool {
		return data.(api.Conversation).ID == group.ID && len(data.(api.Conversation).Members) == 3
	})

	groupMessage, failure := carla.app.SendMessage(group.ID, "cheguei")
	if failure != nil {
		test.Fatal(failure)
	}
	alice.waitFor(events.MessageNew, func(data any) bool { return data.(api.Message).ClientID == groupMessage.ClientID })
	bruno.waitFor(events.MessageNew, func(data any) bool { return data.(api.Message).ClientID == groupMessage.ClientID })
	carla.waitFor(events.MessageStatus, func(data any) bool {
		statusPayload := data.(events.MessageStatusPayload)
		return statusPayload.ConversationID == group.ID && statusPayload.Status == api.StatusDelivered
	})

	if failure := bruno.app.RemoveMember(group.ID, carla.user.ID); failure == nil ||
		failure.Error() != "Só administradores podem remover outros membros." {
		test.Fatalf("membro comum removendo outro: erro = %v", failure)
	}
	if failure := alice.app.RemoveMember(group.ID, carla.user.ID); failure != nil {
		test.Fatalf("admin removendo: %v", failure)
	}
	carla.waitFor(events.ConversationRemoved, func(data any) bool {
		return data.(events.ConversationRemovedPayload).ConversationID == group.ID
	})
	if _, found := carla.conversation(group.ID); found {
		test.Fatal("grupo continua no cache da carla")
	}

	if failure := bruno.app.RemoveMember(group.ID, bruno.user.ID); failure != nil {
		test.Fatalf("sair do grupo: %v", failure)
	}
	if _, found := bruno.conversation(group.ID); found {
		test.Fatal("grupo continua no cache do bruno depois de sair")
	}
	alice.waitFor(events.ConversationUpdated, func(data any) bool {
		conversation := data.(api.Conversation)
		return conversation.ID == group.ID && len(conversation.Members) == 1
	})
}
