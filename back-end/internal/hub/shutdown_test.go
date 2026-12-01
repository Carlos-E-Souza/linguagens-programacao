package hub

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/ws"
)

// TestShutdownNotifiesConnectedClients cobre a promessa do desligamento
// gracioso ao cliente: ele precisa ser avisado de que o servidor está
// saindo para saber que deve reconectar, em vez de ver o socket fechar
// sem explicação.
func TestShutdownNotifiesConnectedClients(test *testing.T) {
	fixture := newHubFixture(test)
	alice, bob, _ := fixture.createUsers(test)

	aliceClient := fixture.addClient(alice.ID)
	_ = fixture.addClient(bob.ID)

	// Parar o hub é o que dispara o aviso de desligamento.
	fixture.stop()

	frame := waitForType(test, aliceClient, ws.TypeServerShutdown, 2*time.Second)

	var envelope ws.Envelope
	if failure := json.Unmarshal(frame, &envelope); failure != nil {
		test.Fatalf("shutdown frame is not a valid envelope: %v", failure)
	}
	if got, want := envelope.Type, ws.TypeServerShutdown; got != want {
		test.Errorf("frame type: got %q, want %q", got, want)
	}
}

// TestShutdownEmptiesTheHub confere que nenhuma conexão sobrevive ao
// desligamento, o que permite ao processo sair sem vazar goroutines.
func TestShutdownEmptiesTheHub(test *testing.T) {
	fixture := newHubFixture(test)
	alice, bob, _ := fixture.createUsers(test)

	fixture.addClient(alice.ID)
	fixture.addClient(bob.ID)

	if got := len(fixture.hub.OnlineUsers()); got != 2 {
		test.Fatalf("online users before shutdown: got %d, want 2", got)
	}

	fixture.stop()

	if got := len(fixture.hub.OnlineUsers()); got != 0 {
		test.Errorf("online users after shutdown: got %d, want 0", got)
	}
}

// TestStopIsSafeWithoutClients protege contra um caminho de desligamento
// que só funcione quando há alguém conectado.
func TestStopIsSafeWithoutClients(test *testing.T) {
	fixture := newHubFixture(test)
	fixture.createUsers(test)

	fixture.stop()

	if got := len(fixture.hub.OnlineUsers()); got != 0 {
		test.Errorf("online users: got %d, want 0", got)
	}
}

// TestMultipleConnectionsPerUser cobre o caso de vários dispositivos: o
// hub indexa os clientes por usuário, então uma segunda conexão não pode
// expulsar a primeira, e a presença só muda quando a última sai.
func TestMultipleConnectionsPerUser(test *testing.T) {
	fixture := newHubFixture(test)
	alice, _, _ := fixture.createUsers(test)

	first := fixture.addClient(alice.ID)
	second := fixture.addClient(alice.ID)

	if !fixture.hub.IsOnline(alice.ID) {
		test.Fatal("user should be online with two connections")
	}

	// Fechar uma conexão precisa manter o usuário online.
	first.close()
	fixture.hub.Unregister(first.Client)

	time.Sleep(100 * time.Millisecond)

	if !fixture.hub.IsOnline(alice.ID) {
		test.Error("user must stay online while a second connection remains")
	}

	// Fechar a última o deixa offline.
	second.close()
	fixture.hub.Unregister(second.Client)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !fixture.hub.IsOnline(alice.ID) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	test.Error("user should be offline once every connection is gone")
}

// TestSlowClientIsDisconnected prova a regra de backpressure: um cliente
// que nunca drena a fila é derrubado em vez de bloquear o hub.
func TestSlowClientIsDisconnected(test *testing.T) {
	fixture := newHubFixture(test)
	alice, bob, conversation := fixture.createUsers(test)

	// Registra bob sem o bombeamento, para ninguém consumir a fila dele.
	slow, slowContext := newClient(bob.ID, nil, 2)
	fixture.hub.Register(slow)
	defer slowContext.Done()

	aliceClient := fixture.addClient(alice.ID)

	// Espera o registro ser processado.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && !fixture.hub.IsOnline(bob.ID) {
		time.Sleep(time.Millisecond)
	}

	// Enche a fila além da capacidade.
	for index := 0; index < 10; index++ {
		fixture.submit(aliceClient, mustEnvelope(ws.TypeMessageSend, ws.SendPayload{
			ClientID:       "flood-" + string(rune('a'+index)),
			ConversationID: conversation.ID,
			Body:           "flood",
		}))
	}

	// O hub precisa continuar atendendo alice enquanto derruba bob.
	waitForType(test, aliceClient, ws.TypeMessageAck, 3*time.Second)

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !fixture.hub.IsOnline(bob.ID) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}

	test.Error("the slow client should have been disconnected")
}

// TestSyncSendsMissedMessages cobre o preenchimento na reconexão: as
// mensagens gravadas enquanto o cliente estava fora precisam chegar,
// seguidas de sync.end.
func TestSyncSendsMissedMessages(test *testing.T) {
	fixture := newHubFixture(test)
	alice, bob, conversation := fixture.createUsers(test)

	// Alice envia duas mensagens enquanto bob está offline.
	aliceClient := fixture.addClient(alice.ID)

	for index := 1; index <= 2; index++ {
		fixture.submit(aliceClient, mustEnvelope(ws.TypeMessageSend, ws.SendPayload{
			ClientID:       "offline-" + string(rune('0'+index)),
			ConversationID: conversation.ID,
			Body:           "while you were away",
		}))
		waitForType(test, aliceClient, ws.TypeMessageAck, 2*time.Second)
	}

	// Grava as mensagens para a consulta de sync encontrá-las.
	if failure := fixture.flushMessages(conversation); failure != nil {
		test.Fatalf("could not seed the history: %v", failure)
	}

	bobClient := fixture.addClient(bob.ID)

	fixture.submit(bobClient, mustEnvelope(ws.TypeSync, ws.SyncPayload{
		Conversations: []ws.ConversationSequence{
			{ConversationID: conversation.ID, LastSequence: 0},
		},
	}))

	// Dois frames message.new, depois o terminador.
	waitForType(test, bobClient, ws.TypeMessageNew, 3*time.Second)
	waitForType(test, bobClient, ws.TypeSyncEnd, 3*time.Second)
}
