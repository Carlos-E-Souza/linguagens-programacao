package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/ws"
)

// heldPersister aceita mensagens mas só responde quando liberado, o que as
// mantém na fila de persistência pelo tempo que o teste precisar.
type heldPersister struct {
	mutex   sync.Mutex
	waiting []chan models.Message
	held    []models.Message
}

func (persister *heldPersister) Enqueue(requestContext context.Context, message models.Message) (<-chan models.Message, error) {
	persister.mutex.Lock()
	defer persister.mutex.Unlock()
	messageChannel := make(chan models.Message, 1)
	persister.waiting = append(persister.waiting, messageChannel)
	persister.held = append(persister.held, message)
	return messageChannel, nil
}

// release responde a toda mensagem retida como "não gravada".
func (persister *heldPersister) release() {
	persister.mutex.Lock()
	defer persister.mutex.Unlock()
	for _, messageChannel := range persister.waiting {
		messageChannel <- models.Message{}
	}
	persister.waiting = nil
}

// TestSyncIncludesMessagesStillInTheQueue cobre a Fase 8: uma mensagem
// aceita mas ainda não gravada faz parte do preenchimento.
func TestSyncIncludesMessagesStillInTheQueue(test *testing.T) {
	fixture := newHubFixture(test)
	alice, bob, conversation := fixture.createUsers(test)

	persister := &heldPersister{}
	hub := New(fixture.hub.configuration, fixture.store, persister)
	requestContext, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); hub.Run(requestContext) }()
	defer func() { persister.release(); stop(); <-done }()

	secondFixture := &hubFixture{test: test, hub: hub, store: fixture.store, fixtureContext: requestContext}

	aliceClient := secondFixture.addClient(alice.ID)
	for index := 1; index <= 2; index++ {
		secondFixture.submit(aliceClient, mustEnvelope(ws.TypeMessageSend, ws.SendPayload{
			ClientID: fmt.Sprintf("queued-%d", index), ConversationID: conversation.ID, Body: "not written yet",
		}))
		// message.new é o sinal de que o hub a aceitou; o ACK espera o
		// persister retido.
		waitForType(test, aliceClient, ws.TypeMessageNew, 2*time.Second)
	}

	bobClient := secondFixture.addClient(bob.ID)
	secondFixture.submit(bobClient, mustEnvelope(ws.TypeSync, ws.SyncPayload{}))
	waitForType(test, bobClient, ws.TypeSyncEnd, 3*time.Second)

	var got []int64
	for {
		frame, found := bobClient.claim(ws.TypeMessageNew)
		if !found {
			break
		}
		var message models.Message
		if failure := json.Unmarshal(mustDecodeData(test, frame), &message); failure != nil {
			test.Fatalf("decode message.new: %v", failure)
		}
		got = append(got, message.Sequence)
	}
	if fmt.Sprint(got) != fmt.Sprint([]int64{1, 2}) {
		test.Errorf("backfill with an unwritten queue: got %v, want [1 2]", got)
	}
}

// TestMergeBackfill cobre a combinação de mensagens gravadas e não confirmadas.
func TestMergeBackfill(test *testing.T) {
	newMessage := func(sequence, messageID int64) models.Message {
		return models.Message{Sequence: sequence, ID: messageID}
	}

	stored := []models.Message{newMessage(3, 30), newMessage(4, 40)}
	unsaved := []models.Message{newMessage(2, 0), newMessage(4, 0), newMessage(6, 0), newMessage(5, 0)}

	got := mergeBackfill(stored, unsaved, 2, 3)

	want := []models.Message{newMessage(3, 30), newMessage(4, 40), newMessage(5, 0)}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		test.Errorf("mergeBackfill: got %v, want %v (after 2, stored rows win, limit 3)", got, want)
	}
}

// TestSlowClientIsClosedWithPolicyViolation confere o código de close que
// a conexão recebe quando o hub a derruba por fila cheia.
func TestSlowClientIsClosedWithPolicyViolation(test *testing.T) {
	fixture := newHubFixture(test)
	alice, _, _ := fixture.createUsers(test)

	client, _ := newClient(alice.ID, nil, 1)
	fixture.hub.Register(client)
	for deadline := time.Now().Add(time.Second); !fixture.hub.IsOnline(alice.ID); {
		if time.Now().After(deadline) {
			test.Fatal("client never became online")
		}
		time.Sleep(time.Millisecond)
	}

	client.trySend([]byte(`{"type":"filler"}`)) // agora a fila está cheia
	fixture.hub.deliverToUser(alice.ID, []byte(`{"type":"overflow"}`))

	if code, _ := client.CloseStatus(); code != websocket.StatusPolicyViolation {
		test.Errorf("close status: got %v, want %v", code, websocket.StatusPolicyViolation)
	}

	// O unregister normal que vem depois não pode sobrescrever o código.
	fixture.hub.Unregister(client)
	if code, _ := client.CloseStatus(); code != websocket.StatusPolicyViolation {
		test.Errorf("close status after unregister: got %v, want %v", code, websocket.StatusPolicyViolation)
	}
}

// TestShutdownClosesWithGoingAway confere o código de close de um
// desligamento gracioso.
func TestShutdownClosesWithGoingAway(test *testing.T) {
	fixture := newHubFixture(test)
	alice, _, _ := fixture.createUsers(test)

	client := fixture.addClient(alice.ID)
	fixture.stop()

	if code, _ := client.CloseStatus(); code != websocket.StatusGoingAway {
		test.Errorf("close status: got %v, want %v", code, websocket.StatusGoingAway)
	}
}

// TestRemovedMemberReceivesConversationUpdate confere que um usuário
// removido de um grupo recebe a atualização listando os membros sem ele.
func TestRemovedMemberReceivesConversationUpdate(test *testing.T) {
	fixture := newHubFixture(test)
	alice, bob, _ := fixture.createUsers(test)
	requestContext := context.Background()

	group, failure := fixture.store.CreateConversation(requestContext, models.ConversationGroup, "team", alice.ID,
		[]int64{alice.ID, bob.ID}, map[int64]string{alice.ID: models.RoleAdmin})
	if failure != nil {
		test.Fatalf("CreateConversation() failed: %v", failure)
	}

	bobClient := fixture.addClient(bob.ID)

	if failure := fixture.store.RemoveMember(requestContext, group.ID, bob.ID); failure != nil {
		test.Fatalf("RemoveMember() failed: %v", failure)
	}
	fixture.hub.Notify(requestContext, Notification{
		Type: NotifyConversationUpdated, ConversationID: group.ID, UserIDs: []int64{bob.ID},
	})

	frame := waitForType(test, bobClient, ws.TypeConversationUpdated, 2*time.Second)

	var payload ws.ConversationUpdatedPayload
	if failure := json.Unmarshal(mustDecodeData(test, frame), &payload); failure != nil {
		test.Fatalf("decode conversation.updated: %v", failure)
	}
	for _, member := range payload.Conversation.Members {
		if member.UserID == bob.ID {
			test.Error("the removed user is still listed as a member")
		}
	}
}

// failingPersister recusa as primeiras fails mensagens, como faz uma fila
// de persistência cheia, e depois se comporta como recordingPersister.
type failingPersister struct {
	recordingPersister
	fails int
}

func (persister *failingPersister) Enqueue(requestContext context.Context, message models.Message) (<-chan models.Message, error) {
	persister.mutex.Lock()
	if persister.fails > 0 {
		persister.fails--
		persister.mutex.Unlock()
		return nil, errors.New("store: persistence queue is full")
	}
	persister.mutex.Unlock()
	return persister.recordingPersister.Enqueue(requestContext, message)
}

// TestRetryAfterEnqueueFailureIsStored prova que uma mensagem recusada
// pela fila de persistência não recebe ACK do cache de deduplicação na
// nova tentativa nem deixa buraco na sequence.
func TestRetryAfterEnqueueFailureIsStored(test *testing.T) {
	fixture := newHubFixture(test)
	alice, _, conversation := fixture.createUsers(test)

	persister := &failingPersister{fails: 1}
	hub := New(fixture.hub.configuration, fixture.store, persister)
	requestContext, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); hub.Run(requestContext) }()
	defer func() { stop(); <-done }()

	secondFixture := &hubFixture{test: test, hub: hub, store: fixture.store, fixtureContext: requestContext}
	aliceClient := secondFixture.addClient(alice.ID)
	send := mustEnvelope(ws.TypeMessageSend, ws.SendPayload{
		ClientID: "retry-me", ConversationID: conversation.ID, Body: "hello",
	})

	secondFixture.submit(aliceClient, send)
	waitForType(test, aliceClient, ws.TypeError, 2*time.Second)

	secondFixture.submit(aliceClient, send)
	frame := waitForType(test, aliceClient, ws.TypeMessageAck, 2*time.Second)
	var ack ws.AckPayload
	if failure := json.Unmarshal(mustDecodeData(test, frame), &ack); failure != nil {
		test.Fatalf("decode message.ack: %v", failure)
	}
	if persister.count() != 1 {
		test.Fatalf("retry was not handed to the persister: %d messages", persister.count())
	}
	if ack.Sequence != 1 || ack.ID == 0 {
		test.Errorf("ack after retry: got sequence %d, id %d; want sequence 1 with an id", ack.Sequence, ack.ID)
	}
}
