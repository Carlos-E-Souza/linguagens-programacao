package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/store"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/ws"
)

// TestReceiptsAreBroadcastOnceAndPersisted cobre a Fase 7: uma confirmação
// de entrega ou leitura chega aos outros membros exatamente uma vez e move
// a marca do membro no banco.
func TestReceiptsAreBroadcastOnceAndPersisted(test *testing.T) {
	fixture := newHubFixture(test)
	alice, bob, conversation := fixture.createUsers(test)

	aliceClient := fixture.addClient(alice.ID)
	bobClient := fixture.addClient(bob.ID)

	cases := []struct {
		kind   string
		status string
	}{
		{ws.TypeMessageDelivered, models.StatusDelivered},
		{ws.TypeMessageRead, models.StatusRead},
	}

	for index, testCase := range cases {
		upTo := int64(index + 1)
		fixture.submit(bobClient, mustEnvelope(testCase.kind, ws.ReadReceiptPayload{
			ConversationID: conversation.ID, UpToSequence: upTo,
		}))

		frame := waitForType(test, aliceClient, ws.TypeMessageStatus, 2*time.Second)

		var status ws.StatusPayload
		if failure := json.Unmarshal(mustDecodeData(test, frame), &status); failure != nil {
			test.Fatalf("decode message.status: %v", failure)
		}
		if status.UserID != bob.ID || status.UpToSequence != upTo || status.Status != testCase.status {
			test.Errorf("%s: got %+v", testCase.kind, status)
		}

		// Uma segunda cópia do mesmo status é a duplicata contra a qual
		// este teste protege.
		for _, extra := range aliceClient.drain(300 * time.Millisecond) {
			if decodeType(test, extra) == ws.TypeMessageStatus {
				test.Errorf("%s: message.status was delivered more than once", testCase.kind)
			}
		}

		// Quem enviou a confirmação não pode recebê-la de volta.
		if _, found := bobClient.claim(ws.TypeMessageStatus); found {
			test.Errorf("%s: the member who confirmed received their own status", testCase.kind)
		}
	}

	// A gravação da marca é assíncrona, então consulta até aparecer.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		members, failure := fixture.store.ListMembers(context.Background(), conversation.ID)
		if failure != nil {
			test.Fatalf("ListMembers() failed: %v", failure)
		}
		for _, member := range members {
			if member.UserID == bob.ID && member.LastDelivered == 2 && member.LastRead == 2 {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	test.Error("bob's watermarks were not persisted (want last_delivered=2, last_read=2)")
}

// TestConcurrentSendsGetUniqueOrderedSequences cobre a Fase 5: muitas
// conexões enviando ao mesmo tempo para uma conversa ainda produzem as
// sequences 1..N sem buraco e sem repetição.
func TestConcurrentSendsGetUniqueOrderedSequences(test *testing.T) {
	fixture := newHubFixture(test)
	alice, bob, conversation := fixture.createUsers(test)

	const perClient = 10
	senders := []*fakeClient{
		fixture.addClient(alice.ID),
		fixture.addClient(alice.ID),
		fixture.addClient(bob.ID),
	}

	var waitGroup sync.WaitGroup
	errorChannel := make(chan error, len(senders)*perClient)
	for senderIndex, client := range senders {
		waitGroup.Add(1)
		go func(senderIndex int, client *fakeClient) {
			defer waitGroup.Done()
			for index := 0; index < perClient; index++ {
				envelope := mustEnvelope(ws.TypeMessageSend, ws.SendPayload{
					ClientID:       fmt.Sprintf("conc-%d-%d", senderIndex, index),
					ConversationID: conversation.ID,
					Body:           "concurrent",
				})
				if failure := fixture.hub.Submit(fixture.fixtureContext, client.Client, envelope, 0); failure != nil {
					errorChannel <- failure
				}
			}
		}(senderIndex, client)
	}
	waitGroup.Wait()
	close(errorChannel)
	for failure := range errorChannel {
		test.Fatalf("Submit() failed: %v", failure)
	}

	var sequences []int64
	for _, client := range senders {
		for index := 0; index < perClient; index++ {
			frame := waitForType(test, client, ws.TypeMessageAck, 3*time.Second)
			var ack ws.AckPayload
			if failure := json.Unmarshal(mustDecodeData(test, frame), &ack); failure != nil {
				test.Fatalf("decode ack: %v", failure)
			}
			sequences = append(sequences, ack.Sequence)
		}
	}

	sort.Slice(sequences, func(left, right int) bool { return sequences[left] < sequences[right] })
	for index, sequence := range sequences {
		if want := int64(index + 1); sequence != want {
			test.Fatalf("sequences are not 1..%d without gaps or repeats: %v", len(senders)*perClient, sequences)
		}
	}
}

// TestReconnectSyncDeliversMissedMessagesOnce cobre a Fase 8: um membro
// que viu a mensagem 1, ficou offline e voltou recebe exatamente as
// mensagens depois da 1, em ordem, e então sync.end.
func TestReconnectSyncDeliversMissedMessagesOnce(test *testing.T) {
	fixture := newHubFixture(test)
	alice, bob, conversation := fixture.createUsers(test)

	aliceClient := fixture.addClient(alice.ID)
	bobClient := fixture.addClient(bob.ID)

	send := func(count int) {
		fixture.submit(aliceClient, mustEnvelope(ws.TypeMessageSend, ws.SendPayload{
			ClientID:       fmt.Sprintf("reconnect-%d", count),
			ConversationID: conversation.ID,
			Body:           fmt.Sprintf("message %d", count),
		}))
		waitForType(test, aliceClient, ws.TypeMessageAck, 2*time.Second)
	}

	send(1)
	waitForType(test, bobClient, ws.TypeMessageNew, 2*time.Second)

	// Bob cai.
	bobClient.close()
	fixture.hub.Unregister(bobClient.Client)

	send(2)
	send(3)

	if failure := fixture.flushMessages(conversation); failure != nil {
		test.Fatalf("could not persist the history: %v", failure)
	}

	bobAgain := fixture.addClient(bob.ID)
	fixture.submit(bobAgain, mustEnvelope(ws.TypeSync, ws.SyncPayload{
		Conversations: []ws.ConversationSequence{{ConversationID: conversation.ID, LastSequence: 1}},
	}))

	waitForType(test, bobAgain, ws.TypeSyncEnd, 3*time.Second)

	var got []int64
	for {
		frame, found := bobAgain.claim(ws.TypeMessageNew)
		if !found {
			break
		}
		var message models.Message
		if failure := json.Unmarshal(mustDecodeData(test, frame), &message); failure != nil {
			test.Fatalf("decode message.new: %v", failure)
		}
		got = append(got, message.Sequence)
	}

	if fmt.Sprint(got) != fmt.Sprint([]int64{2, 3}) {
		test.Errorf("synced sequences: got %v, want [2 3]", got)
	}
}

// TestAcceptedMessagesSurviveShutdown cobre a Fase 10 com o pool de
// persistência real: toda mensagem confirmada está no banco depois que o
// hub para e o pool é encerrado, na mesma ordem usada por cmd/server.
func TestAcceptedMessagesSurviveShutdown(test *testing.T) {
	fixture := newHubFixture(test)
	alice, _, conversation := fixture.createUsers(test)

	// Um intervalo de despacho lento faz as mensagens ainda estarem na
	// fila quando o desligamento começa, que é o caso que as perdia.
	pool := store.NewPool(fixture.store, store.Options{
		Workers:     2,
		QueueSize:   128,
		BatchSize:   1000,
		FlushEvery:  time.Hour,
		EnqueueWait: time.Second,
	})

	hub := New(fixture.hub.configuration, fixture.store, pool)
	requestContext, stopHub := context.WithCancel(context.Background())
	hubDone := make(chan struct{})
	go func() {
		defer close(hubDone)
		hub.Run(requestContext)
	}()

	client, _ := newClient(alice.ID, nil, 256)
	hub.Register(client)

	const total = 50
	for index := 0; index < total; index++ {
		envelope := mustEnvelope(ws.TypeMessageSend, ws.SendPayload{
			ClientID:       fmt.Sprintf("shutdown-%d", index),
			ConversationID: conversation.ID,
			Body:           "must survive",
		})
		if failure := hub.Submit(context.Background(), client, envelope, 0); failure != nil {
			test.Fatalf("Submit() failed: %v", failure)
		}
	}

	// Espera até toda mensagem ser aceita pelo hub, que é o momento em que
	// ela foi entregue e passada ao pool.
	accepted := 0
	deadline := time.After(3 * time.Second)
	for accepted < total {
		select {
		case frame := <-client.send:
			if envelopeType(frame) == ws.TypeMessageNew {
				accepted++
			}
		case <-deadline:
			test.Fatalf("only %d of %d messages were accepted", accepted, total)
		}
	}

	stopHub()
	<-hubDone

	shutdownContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if failure := pool.Shutdown(shutdownContext); failure != nil {
		test.Fatalf("pool.Shutdown() failed: %v", failure)
	}

	stored, failure := fixture.store.ListMessages(context.Background(), conversation.ID, 0, 100)
	if failure != nil {
		test.Fatalf("ListMessages() failed: %v", failure)
	}
	if got := len(stored); got != total {
		test.Errorf("messages in the database after shutdown: got %d, want %d", got, total)
	}
}
