package queue

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/cache"
)

// harness junta uma fila sobre um cache real e um "servidor" que registra os client_ids enviados.
type harness struct {
	test   *testing.T
	path   string
	cache  *cache.Cache
	queue  *Queue
	sent   []string
	online bool
	clock  time.Time
}

func newHarness(test *testing.T, path string) *harness {
	test.Helper()
	localCache, failure := cache.Open(path)
	if failure != nil {
		test.Fatal(failure)
	}
	test.Cleanup(func() { localCache.Close() })
	if failure := localCache.SaveConversations(context.Background(), []api.Conversation{{ID: 1, Type: "direct"}}); failure != nil {
		test.Fatal(failure)
	}
	testHarness := &harness{test: test, path: path, cache: localCache, online: true, clock: time.Unix(1000, 0)}
	testHarness.queue = New(localCache, func(message api.Message) error {
		if !testHarness.online {
			return errors.New("sem conexão")
		}
		testHarness.sent = append(testHarness.sent, message.ClientID)
		return nil
	}, Options{AckTimeout: 10 * time.Second})
	testHarness.queue.now = func() time.Time { return testHarness.clock }
	return testHarness
}

func (testHarness *harness) add(clientID string) {
	testHarness.test.Helper()
	message := api.Message{ClientID: clientID, ConversationID: 1, SenderID: 7, Body: "msg " + clientID, CreatedAt: testHarness.clock}
	if failure := testHarness.queue.Add(context.Background(), message); failure != nil {
		testHarness.test.Fatal(failure)
	}
}

func (testHarness *harness) pending() []string {
	testHarness.test.Helper()
	items, failure := testHarness.cache.PendingSends(context.Background())
	if failure != nil {
		testHarness.test.Fatal(failure)
	}
	clientIDs := []string{}
	for _, message := range items {
		clientIDs = append(clientIDs, message.ClientID)
	}
	return clientIDs
}

func (testHarness *harness) takeSent() []string {
	sent := testHarness.sent
	testHarness.sent = nil
	if sent == nil {
		return []string{}
	}
	return sent
}

func expect(test *testing.T, what string, got, want []string) {
	test.Helper()
	if !reflect.DeepEqual(got, want) {
		test.Fatalf("%s = %v, esperava %v", what, got, want)
	}
}

func TestAddSendsImmediatelyAndAckRemoves(test *testing.T) {
	testHarness := newHarness(test, filepath.Join(test.TempDir(), "q.db"))
	testHarness.add("a")
	testHarness.add("b")
	expect(test, "enviadas", testHarness.takeSent(), []string{"a", "b"})
	expect(test, "fila", testHarness.pending(), []string{"a", "b"})

	testHarness.queue.Ack(context.Background(), "a")
	expect(test, "fila após ACK", testHarness.pending(), []string{"b"})

	testHarness.queue.Fail(context.Background(), "b")
	expect(test, "fila após erro", testHarness.pending(), []string{})
}

func TestOfflineMessagesAreSentInOrderOnReconnect(test *testing.T) {
	testHarness := newHarness(test, filepath.Join(test.TempDir(), "q.db"))
	testHarness.add("a")
	testHarness.online = false
	testHarness.add("b")
	testHarness.add("c")
	expect(test, "enviadas", testHarness.takeSent(), []string{"a"})

	// Reconexão: a fila inteira vai de novo, na ordem original (inclusive "a", que pode ter se perdido).
	testHarness.online = true
	testHarness.queue.ResendAll(context.Background())
	expect(test, "reenviadas", testHarness.takeSent(), []string{"a", "b", "c"})
}

func TestFailedSendStopsSoLaterMessagesDoNotJumpAhead(test *testing.T) {
	testHarness := newHarness(test, filepath.Join(test.TempDir(), "q.db"))
	testHarness.online = false
	testHarness.add("a")
	testHarness.online = true
	calls := 0
	testHarness.queue.send = func(message api.Message) error {
		calls++
		if message.ClientID == "a" {
			return errors.New("buffer cheio")
		}
		testHarness.sent = append(testHarness.sent, message.ClientID)
		return nil
	}
	testHarness.add("b")
	expect(test, "enviadas", testHarness.takeSent(), []string{})
	if calls != 1 {
		test.Fatalf("send chamado %d vezes; deveria parar em a", calls)
	}
}

func TestRetryDueResendsOnlyAfterTimeout(test *testing.T) {
	testHarness := newHarness(test, filepath.Join(test.TempDir(), "q.db"))
	testHarness.add("a")
	testHarness.clock = testHarness.clock.Add(5 * time.Second)
	testHarness.add("b")
	testHarness.takeSent()

	testHarness.clock = testHarness.clock.Add(6 * time.Second) // "a" com 11s sem ACK, "b" com 6s
	testHarness.queue.RetryDue(context.Background())
	expect(test, "reenviadas após 11s", testHarness.takeSent(), []string{"a"})

	testHarness.queue.Ack(context.Background(), "a")
	testHarness.clock = testHarness.clock.Add(5 * time.Second)
	testHarness.queue.RetryDue(context.Background())
	expect(test, "reenviadas após mais 5s", testHarness.takeSent(), []string{"b"})
}

func TestQueueSurvivesRestart(test *testing.T) {
	path := filepath.Join(test.TempDir(), "q.db")
	testHarness := newHarness(test, path)
	testHarness.online = false
	testHarness.add("a")
	testHarness.add("b")
	testHarness.cache.Close()

	// "Reabrir o app": novo cache e nova fila sobre o mesmo arquivo.
	secondHarness := newHarness(test, path)
	secondHarness.queue.ResendAll(context.Background())
	expect(test, "enviadas após reinício", secondHarness.takeSent(), []string{"a", "b"})

	messages, _ := secondHarness.cache.ListMessages(context.Background(), 1, 0, 10)
	if len(messages) != 2 || messages[0].Status != api.StatusPending || messages[0].SenderID != 7 {
		test.Fatalf("mensagens pendentes no cache = %+v", messages)
	}
}
