package hub

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/config"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/db"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/ws"
)

// recordingPersister captura as mensagens que o hub entrega e responde com
// uma linha gravada sintética, para que um teste confira a persistência e
// o ACK com ID real sem ir ao banco.
type recordingPersister struct {
	mutex    sync.Mutex
	messages []models.Message
	nextID   int64
}

func (recorder *recordingPersister) Enqueue(requestContext context.Context, message models.Message) (<-chan models.Message, error) {
	recorder.mutex.Lock()
	recorder.nextID++
	message.ID = recorder.nextID
	recorder.messages = append(recorder.messages, message)
	recorder.mutex.Unlock()

	// Com buffer e já preenchido: o worker entregaria de forma assíncrona,
	// mas um dublê de teste pode responder na hora.
	stored := make(chan models.Message, 1)
	stored <- message

	return stored, nil
}

func (recorder *recordingPersister) count() int {
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()
	return len(recorder.messages)
}

// hubFixture monta um hub com banco real mas sem rede, para que a lógica
// de roteamento seja testada de forma determinística.
type hubFixture struct {
	test           *testing.T
	hub            *Hub
	store          *db.Store
	persister      *recordingPersister
	fixtureContext context.Context
	cancel         context.CancelFunc
	done           chan struct{}
}

func newHubFixture(test *testing.T) *hubFixture {
	test.Helper()

	handle, failure := db.Open(context.Background(), filepath.Join(test.TempDir(), "hub.db"))
	if failure != nil {
		test.Fatalf("db.Open() failed: %v", failure)
	}
	test.Cleanup(func() { handle.Close() })

	if failure := db.Migrate(context.Background(), handle); failure != nil {
		test.Fatalf("db.Migrate() failed: %v", failure)
	}

	configuration := config.Config{
		ClientQueueSize:   64,
		MessageLimitChars: 4000,
	}

	store := db.NewStore(handle)
	persister := &recordingPersister{}
	hub := New(configuration, store, persister)

	requestContext, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)
		hub.Run(requestContext)
	}()

	fixture := &hubFixture{
		test: test, hub: hub, store: store, persister: persister,
		fixtureContext: requestContext, cancel: cancel, done: done,
	}
	test.Cleanup(fixture.stop)

	return fixture
}

func (fixture *hubFixture) stop() {
	fixture.cancel()
	select {
	case <-fixture.done:
	case <-time.After(3 * time.Second):
		fixture.test.Error("hub did not stop within the timeout")
	}
}

// fakeClient é um cliente conectado sem socket: ele se registra no hub e
// coleta os frames que teriam sido escritos.
type fakeClient struct {
	*Client
	inbox chan []byte

	// pending guarda frames recebidos mas ainda não pedidos, para que um
	// helper procure um frame posterior sem perder um anterior.
	pendingMutex sync.Mutex
	pending      [][]byte
}

// keep guarda um frame recebido mas ainda não reivindicado.
func (client *fakeClient) keep(frame []byte) {
	client.pendingMutex.Lock()
	defer client.pendingMutex.Unlock()
	client.pending = append(client.pending, frame)
}

// claim remove e devolve o primeiro frame guardado do tipo informado.
func (client *fakeClient) claim(want string) ([]byte, bool) {
	client.pendingMutex.Lock()
	defer client.pendingMutex.Unlock()

	for index, frame := range client.pending {
		if envelopeType(frame) == want {
			client.pending = append(client.pending[:index], client.pending[index+1:]...)
			return frame, true
		}
	}

	return nil, false
}

func (client *fakeClient) drain(timeout time.Duration) [][]byte {
	deadline := time.After(timeout)
	var frames [][]byte

	for {
		select {
		case frame := <-client.inbox:
			frames = append(frames, frame)
		case <-deadline:
			return frames
		}
	}
}

// addClient registra um cliente inventado para o usuário e bombeia a fila de saída dele.
func (fixture *hubFixture) addClient(userID int64) *fakeClient {
	fixture.test.Helper()

	client, clientContext := newClient(userID, nil, 64)
	targetClient := &fakeClient{Client: client, inbox: make(chan []byte, 64)}

	// Faz o papel da goroutine de escrita: copia os frames enfileirados
	// para a caixa de entrada, para o teste poder inspecioná-los.
	go func() {
		for {
			frame, found := client.Next(clientContext)
			if !found {
				close(targetClient.inbox)
				return
			}
			select {
			case targetClient.inbox <- frame:
			case <-clientContext.Done():
				close(targetClient.inbox)
				return
			}
		}
	}()

	fixture.hub.Register(client)

	// Espera o hub processar o registro; senão a primeira mensagem pode
	// ser roteada antes de o cliente ser conhecido.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if fixture.hub.IsOnline(userID) {
			return targetClient
		}
		time.Sleep(time.Millisecond)
	}

	fixture.test.Fatalf("client %d never became online", userID)
	return nil
}

// submit enfileira um frame como se tivesse chegado do cliente.
func (fixture *hubFixture) submit(client *fakeClient, envelope ws.Envelope) {
	fixture.test.Helper()

	if failure := fixture.hub.Submit(fixture.fixtureContext, client.Client, envelope, 0); failure != nil {
		fixture.test.Fatalf("Submit() failed: %v", failure)
	}
}

// createUsers cadastra dois usuários e uma conversa individual entre eles.
func (fixture *hubFixture) createUsers(test *testing.T) (models.User, models.User, models.Conversation) {
	test.Helper()

	requestContext := context.Background()

	alice, failure := fixture.store.CreateUser(requestContext, "alice", "Alice", "hash")
	if failure != nil {
		test.Fatalf("CreateUser(alice) failed: %v", failure)
	}
	bob, failure := fixture.store.CreateUser(requestContext, "bob", "Bob", "hash")
	if failure != nil {
		test.Fatalf("CreateUser(bob) failed: %v", failure)
	}

	conversation, failure := fixture.store.CreateConversation(requestContext,
		models.ConversationDirect, "", alice.ID, []int64{alice.ID, bob.ID}, nil)
	if failure != nil {
		test.Fatalf("CreateConversation() failed: %v", failure)
	}

	return alice, bob, conversation
}

// flushMessages grava no store real as mensagens coletadas pelo persister
// de gravação, fazendo o papel do worker pool de persistência. É o que
// permite a um teste de sync ler um histórico de volta.
func (fixture *hubFixture) flushMessages(conversation models.Conversation) error {
	fixture.persister.mutex.Lock()
	batch := make([]models.Message, len(fixture.persister.messages))
	copy(batch, fixture.persister.messages)
	fixture.persister.mutex.Unlock()

	if len(batch) == 0 {
		return nil
	}

	_, failure := fixture.store.InsertMessages(context.Background(), batch)
	return failure
}

// envelopeType devolve o tipo de envelope de um frame bruto, ou uma
// string vazia quando o frame não pode ser decodificado.
//
// De propósito não recebe *testing.T: claim o chama segurando um mutex, e
// um t.Fatalf ali deixaria a trava presa.
func envelopeType(frame []byte) string {
	var envelope ws.Envelope
	if failure := json.Unmarshal(frame, &envelope); failure != nil {
		return ""
	}
	return envelope.Type
}

// decodeType é o invólucro para os testes que falha de forma visível com entrada inválida.
func decodeType(test *testing.T, frame []byte) string {
	test.Helper()

	kind := envelopeType(frame)
	if kind == "" {
		test.Fatalf("frame is not a valid envelope: %s", frame)
	}
	return kind
}

// waitForType devolve o primeiro frame do tipo desejado, guardando todos
// os outros para que uma busca posterior ainda os encontre.
//
// Frames nunca são descartados: um teste que espera message.new e depois
// sync.end perderia o terminador se ele chegasse primeiro.
func waitForType(test *testing.T, client *fakeClient, want string, timeout time.Duration) []byte {
	test.Helper()

	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		// Confere o que já está guardado antes de esperar por mais.
		if frame, found := client.claim(want); found {
			return frame
		}

		for _, frame := range client.drain(50 * time.Millisecond) {
			client.keep(frame)
		}
	}

	test.Fatalf("no %q frame received within %s", want, timeout)
	return nil
}

func TestSendMessageIsAcknowledgedAndDelivered(test *testing.T) {
	fixture := newHubFixture(test)
	alice, bob, conversation := fixture.createUsers(test)

	aliceClient := fixture.addClient(alice.ID)
	bobClient := fixture.addClient(bob.ID)

	fixture.submit(aliceClient, mustEnvelope(ws.TypeMessageSend, ws.SendPayload{
		ClientID:       "client-1",
		ConversationID: conversation.ID,
		Body:           "hello bob",
	}))

	ackFrame := waitForType(test, aliceClient, ws.TypeMessageAck, 2*time.Second)
	var ack ws.AckPayload
	if failure := json.Unmarshal(mustDecodeData(test, ackFrame), &ack); failure != nil {
		test.Fatalf("decode ack: %v", failure)
	}
	if got, want := ack.ClientID, "client-1"; got != want {
		test.Errorf("ack client_id: got %q, want %q", got, want)
	}
	if got, want := ack.Sequence, int64(1); got != want {
		test.Errorf("ack sequence: got %d, want %d", got, want)
	}
	// O ACK precisa trazer o ID atribuído pelo banco, não zero: o cliente
	// grava esse valor no cache e o usa para casar os frames message.new,
	// então um zero corromperia esse mapeamento.
	if ack.ID == 0 {
		test.Error("ack id must be the stored message id, got 0")
	}
	if ack.CreatedAt == "" {
		test.Error("ack created_at must be set")
	}

	// Bob precisa receber a mensagem.
	newFrame := waitForType(test, bobClient, ws.TypeMessageNew, 2*time.Second)
	var message models.Message
	if failure := json.Unmarshal(mustDecodeData(test, newFrame), &message); failure != nil {
		test.Fatalf("decode message.new: %v", failure)
	}
	if got, want := message.Body, "hello bob"; got != want {
		test.Errorf("body: got %q, want %q", got, want)
	}
	if got, want := message.SenderID, alice.ID; got != want {
		test.Errorf("sender: got %d, want %d", got, want)
	}

	// E ela precisa ter sido entregue ao pool de persistência.
	if got, want := fixture.persister.count(), 1; got != want {
		test.Errorf("persisted messages: got %d, want %d", got, want)
	}
}

// TestSendMessageDeduplicatesByClientID é a garantia de que depende o
// fluxo de reenvio: o mesmo client_id não pode criar uma segunda mensagem.
func TestSendMessageDeduplicatesByClientID(test *testing.T) {
	fixture := newHubFixture(test)
	alice, _, conversation := fixture.createUsers(test)

	aliceClient := fixture.addClient(alice.ID)

	payload := ws.SendPayload{ClientID: "same-id", ConversationID: conversation.ID, Body: "once"}

	fixture.submit(aliceClient, mustEnvelope(ws.TypeMessageSend, payload))
	first := waitForType(test, aliceClient, ws.TypeMessageAck, 2*time.Second)

	fixture.submit(aliceClient, mustEnvelope(ws.TypeMessageSend, payload))
	second := waitForType(test, aliceClient, ws.TypeMessageAck, 2*time.Second)

	var firstAck, secondAck ws.AckPayload
	_ = json.Unmarshal(mustDecodeData(test, first), &firstAck)
	_ = json.Unmarshal(mustDecodeData(test, second), &secondAck)

	if firstAck.Sequence != secondAck.Sequence {
		test.Errorf("duplicate got a new sequence: %d then %d", firstAck.Sequence, secondAck.Sequence)
	}
	if firstAck.ID != secondAck.ID {
		test.Errorf("duplicate got a different id: %d then %d", firstAck.ID, secondAck.ID)
	}
	if got, want := fixture.persister.count(), 1; got != want {
		test.Errorf("persisted messages: got %d, want %d", got, want)
	}
}

// TestSendToForeignConversationIsRejected cobre o caminho de autorização.
func TestSendToForeignConversationIsRejected(test *testing.T) {
	fixture := newHubFixture(test)
	alice, bob, _ := fixture.createUsers(test)

	// Uma conversa entre alice e bob da qual carol não participa.
	carol, failure := fixture.store.CreateUser(context.Background(), "carol", "Carol", "hash")
	if failure != nil {
		test.Fatalf("CreateUser(carol) failed: %v", failure)
	}

	conversation, failure := fixture.store.CreateConversation(context.Background(),
		models.ConversationDirect, "", alice.ID, []int64{alice.ID, bob.ID}, nil)
	if failure != nil {
		test.Fatalf("CreateConversation() failed: %v", failure)
	}

	carolClient := fixture.addClient(carol.ID)

	fixture.submit(carolClient, mustEnvelope(ws.TypeMessageSend, ws.SendPayload{
		ClientID:       "intruder",
		ConversationID: conversation.ID,
		Body:           "let me in",
	}))

	frame := waitForType(test, carolClient, ws.TypeError, 2*time.Second)

	var errorPayload ws.ErrorPayload
	if failure := json.Unmarshal(mustDecodeData(test, frame), &errorPayload); failure != nil {
		test.Fatalf("decode error: %v", failure)
	}
	if got, want := errorPayload.Code, "not_a_member"; got != want {
		test.Errorf("error code: got %q, want %q", got, want)
	}
	if got, want := fixture.persister.count(), 0; got != want {
		test.Errorf("persisted messages: got %d, want %d", got, want)
	}
}

// TestSendValidationErrors cobre as rejeições baratas.
func TestSendValidationErrors(test *testing.T) {
	fixture := newHubFixture(test)
	alice, _, conversation := fixture.createUsers(test)

	cases := []struct {
		name    string
		payload ws.SendPayload
		want    string
	}{
		{
			"empty body",
			ws.SendPayload{ClientID: "c1", ConversationID: conversation.ID, Body: "   "},
			"empty_body",
		},
		{
			"missing client id",
			ws.SendPayload{ConversationID: conversation.ID, Body: "hi"},
			"missing_client_id",
		},
		{
			"missing conversation",
			ws.SendPayload{ClientID: "c2", Body: "hi"},
			"invalid_conversation_id",
		},
	}

	for _, testCase := range cases {
		test.Run(testCase.name, func(test *testing.T) {
			client := fixture.addClient(alice.ID)
			fixture.submit(client, mustEnvelope(ws.TypeMessageSend, testCase.payload))

			frame := waitForType(test, client, ws.TypeError, 2*time.Second)

			var errorPayload ws.ErrorPayload
			if failure := json.Unmarshal(mustDecodeData(test, frame), &errorPayload); failure != nil {
				test.Fatalf("decode error: %v", failure)
			}
			if got := errorPayload.Code; got != testCase.want {
				test.Errorf("error code: got %q, want %q", got, testCase.want)
			}
		})
	}
}

// TestSendRejectsBodyOverLimit protege o limite de tamanho da mensagem.
func TestSendRejectsBodyOverLimit(test *testing.T) {
	fixture := newHubFixture(test)
	alice, _, conversation := fixture.createUsers(test)

	client := fixture.addClient(alice.ID)

	longText := make([]rune, fixture.hub.configuration.MessageLimitChars+1)
	for index := range longText {
		longText[index] = 'a'
	}

	fixture.submit(client, mustEnvelope(ws.TypeMessageSend, ws.SendPayload{
		ClientID: "too-long", ConversationID: conversation.ID, Body: string(longText),
	}))

	frame := waitForType(test, client, ws.TypeError, 2*time.Second)

	var errorPayload ws.ErrorPayload
	if failure := json.Unmarshal(mustDecodeData(test, frame), &errorPayload); failure != nil {
		test.Fatalf("decode error: %v", failure)
	}
	if got, want := errorPayload.Code, "body_too_long"; got != want {
		test.Errorf("error code: got %q, want %q", got, want)
	}
}

// TestUnknownTypeIsRejected impede que um erro de digitação no cliente
// falhe em silêncio.
func TestUnknownTypeIsRejected(test *testing.T) {
	fixture := newHubFixture(test)
	alice, _, _ := fixture.createUsers(test)

	client := fixture.addClient(alice.ID)
	fixture.submit(client, ws.Envelope{Type: "nonsense"})

	frame := waitForType(test, client, ws.TypeError, 2*time.Second)

	var errorPayload ws.ErrorPayload
	if failure := json.Unmarshal(mustDecodeData(test, frame), &errorPayload); failure != nil {
		test.Fatalf("decode error: %v", failure)
	}
	if got, want := errorPayload.Code, "unknown_type"; got != want {
		test.Errorf("error code: got %q, want %q", got, want)
	}
}

// TestSequenceIncreasesAcrossMessages confere a ordenação dentro de uma
// conversa.
func TestSequenceIncreasesAcrossMessages(test *testing.T) {
	fixture := newHubFixture(test)
	alice, _, conversation := fixture.createUsers(test)

	client := fixture.addClient(alice.ID)

	for index := 1; index <= 3; index++ {
		fixture.submit(client, mustEnvelope(ws.TypeMessageSend, ws.SendPayload{
			ClientID:       clientIDFor(index),
			ConversationID: conversation.ID,
			Body:           "message",
		}))

		frame := waitForType(test, client, ws.TypeMessageAck, 2*time.Second)

		var ack ws.AckPayload
		if failure := json.Unmarshal(mustDecodeData(test, frame), &ack); failure != nil {
			test.Fatalf("decode ack: %v", failure)
		}
		if got, want := ack.Sequence, int64(index); got != want {
			test.Errorf("sequence %d: got %d, want %d", index, got, want)
		}
	}
}

// TestPresenceBroadcastOnConnect confere que um contato fica sabendo
// quando um usuário entra.
func TestPresenceBroadcastOnConnect(test *testing.T) {
	fixture := newHubFixture(test)
	alice, bob, _ := fixture.createUsers(test)

	bobClient := fixture.addClient(bob.ID)
	// Deixa o registro de bob assentar antes de alice conectar.
	time.Sleep(50 * time.Millisecond)

	aliceClient := fixture.addClient(alice.ID)

	frame := waitForType(test, bobClient, ws.TypePresence, 3*time.Second)

	var presence ws.PresencePayload
	if failure := json.Unmarshal(mustDecodeData(test, frame), &presence); failure != nil {
		test.Fatalf("decode presence: %v", failure)
	}
	if got, want := presence.UserID, alice.ID; got != want {
		test.Errorf("presence user: got %d, want %d", got, want)
	}
	if !presence.Online {
		test.Error("expected online: true")
	}

	_ = aliceClient
}

// TestIsOnlineTracksConnections cobre a consulta de presença usada pela
// API REST.
func TestIsOnlineTracksConnections(test *testing.T) {
	fixture := newHubFixture(test)
	alice, _, _ := fixture.createUsers(test)

	if fixture.hub.IsOnline(alice.ID) {
		test.Fatal("user should be offline before connecting")
	}

	client := fixture.addClient(alice.ID)

	if !fixture.hub.IsOnline(alice.ID) {
		test.Error("user should be online after connecting")
	}

	client.close()
	fixture.hub.Unregister(client.Client)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !fixture.hub.IsOnline(alice.ID) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	test.Error("user should be offline after disconnecting")
}

// mustDecodeData extrai o campo data de um envelope.
func mustDecodeData(test *testing.T, frame []byte) []byte {
	test.Helper()

	var envelope ws.Envelope
	if failure := json.Unmarshal(frame, &envelope); failure != nil {
		test.Fatalf("frame is not a valid envelope: %v", failure)
	}
	return envelope.Data
}

// clientIDFor monta um client ID estável para a n-ésima mensagem.
func clientIDFor(count int) string {
	return "client-" + string(rune('0'+count))
}
