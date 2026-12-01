package store

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/db"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
)

// newStoreFixture abre um banco migrado e devolve um Store real, para que
// estes testes exercitem o SQL de verdade em vez de um dublê.
func newStoreFixture(test *testing.T) *db.Store {
	test.Helper()

	handle, failure := db.Open(context.Background(), filepath.Join(test.TempDir(), "pool.db"))
	if failure != nil {
		test.Fatalf("db.Open() failed: %v", failure)
	}
	test.Cleanup(func() { handle.Close() })

	if failure := db.Migrate(context.Background(), handle); failure != nil {
		test.Fatalf("db.Migrate() failed: %v", failure)
	}

	return db.NewStore(handle)
}

// seedConversation cria os usuários e a conversa de que uma mensagem
// precisa, para satisfazer as chaves estrangeiras.
func seedConversation(test *testing.T, store *db.Store) models.Conversation {
	test.Helper()

	requestContext := context.Background()

	alice, failure := store.CreateUser(requestContext, "alice", "Alice", "hash")
	if failure != nil {
		test.Fatalf("CreateUser(alice) failed: %v", failure)
	}
	bob, failure := store.CreateUser(requestContext, "bob", "Bob", "hash")
	if failure != nil {
		test.Fatalf("CreateUser(bob) failed: %v", failure)
	}

	conversation, failure := store.CreateConversation(requestContext,
		models.ConversationDirect, "", alice.ID, []int64{alice.ID, bob.ID}, nil)
	if failure != nil {
		test.Fatalf("CreateConversation() failed: %v", failure)
	}

	return conversation
}

// TestPoolPersistsEnqueuedMessages é a garantia de ponta a ponta: o que o
// hub enfileira acaba no banco depois de um despacho.
func TestPoolPersistsEnqueuedMessages(test *testing.T) {
	requestContext := context.Background()
	store := newStoreFixture(test)
	conversation := seedConversation(test, store)

	pool := NewPool(store, Options{
		Workers:     1,
		QueueSize:   16,
		BatchSize:   4,
		FlushEvery:  20 * time.Millisecond,
		EnqueueWait: time.Second,
	})

	for index := 1; index <= 3; index++ {
		message := models.Message{
			ConversationID: conversation.ID,
			Sequence:       int64(index),
			SenderID:       conversation.CreatedBy,
			ClientID:       "client-" + string(rune('0'+index)),
			Body:           "body",
			CreatedAt:      time.Now().UTC(),
		}
		if _, failure := pool.Enqueue(requestContext, message); failure != nil {
			test.Fatalf("Enqueue(%d) failed: %v", index, failure)
		}
	}

	// Espera o despacho em vez de disputar com ele.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		messages, failure := store.ListMessages(requestContext, conversation.ID, 0, 10)
		if failure != nil {
			test.Fatalf("ListMessages() failed: %v", failure)
		}
		if len(messages) == 3 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	messages, failure := store.ListMessages(requestContext, conversation.ID, 0, 10)
	if failure != nil {
		test.Fatalf("ListMessages() failed: %v", failure)
	}
	if got, want := len(messages), 3; got != want {
		test.Fatalf("persisted messages: got %d, want %d", got, want)
	}

	// As linhas devolvidas trazem os IDs e sequences atribuídos.
	for index, message := range messages {
		if message.ID == 0 {
			test.Errorf("message %d has no ID", index)
		}
		if got, want := message.Sequence, int64(index+1); got != want {
			test.Errorf("message %d sequence: got %d, want %d", index, got, want)
		}
	}

	// last_sequence precisa ter avançado para o hub poder se inicializar.
	last, failure := store.LastSequence(requestContext, conversation.ID)
	if failure != nil {
		test.Fatalf("LastSequence() failed: %v", failure)
	}
	if got, want := last, int64(3); got != want {
		test.Errorf("last_sequence: got %d, want %d", got, want)
	}

	if failure := pool.Shutdown(requestContext); failure != nil {
		test.Fatalf("Shutdown() failed: %v", failure)
	}
}

// TestPoolShutdownDrainsQueue cobre a promessa do desligamento gracioso:
// uma mensagem aceita antes do desligamento ainda precisa ser gravada.
func TestPoolShutdownDrainsQueue(test *testing.T) {
	requestContext := context.Background()
	store := newStoreFixture(test)
	conversation := seedConversation(test, store)

	pool := NewPool(store, Options{
		Workers:     1,
		QueueSize:   64,
		BatchSize:   64,        // grande, para nada despachar antes da hora
		FlushEvery:  time.Hour, // na prática, nunca
		EnqueueWait: time.Second,
	})

	for index := 1; index <= 5; index++ {
		if _, failure := pool.Enqueue(requestContext, models.Message{
			ConversationID: conversation.ID,
			Sequence:       int64(index),
			SenderID:       conversation.CreatedBy,
			ClientID:       "drain-" + string(rune('0'+index)),
			Body:           "pending",
			CreatedAt:      time.Now().UTC(),
		}); failure != nil {
			test.Fatalf("Enqueue(%d) failed: %v", index, failure)
		}
	}

	if failure := pool.Shutdown(requestContext); failure != nil {
		test.Fatalf("Shutdown() failed: %v", failure)
	}

	messages, failure := store.ListMessages(requestContext, conversation.ID, 0, 10)
	if failure != nil {
		test.Fatalf("ListMessages() failed: %v", failure)
	}
	if got, want := len(messages), 5; got != want {
		test.Errorf("messages after shutdown: got %d, want %d (queue was not drained)", got, want)
	}
}

// TestPoolRejectsEnqueueAfterShutdown documenta que o pool falha de forma
// visível em vez de aceitar uma mensagem que nunca vai gravar.
func TestPoolRejectsEnqueueAfterShutdown(test *testing.T) {
	requestContext := context.Background()
	store := newStoreFixture(test)
	conversation := seedConversation(test, store)

	pool := NewPool(store, DefaultOptions(8, 1))

	if failure := pool.Shutdown(requestContext); failure != nil {
		test.Fatalf("Shutdown() failed: %v", failure)
	}

	_, failure := pool.Enqueue(requestContext, models.Message{
		ConversationID: conversation.ID,
		Sequence:       1,
		SenderID:       conversation.CreatedBy,
		ClientID:       "late",
		Body:           "too late",
		CreatedAt:      time.Now().UTC(),
	})
	if failure == nil {
		test.Error("expected an error when enqueuing into a closed pool")
	}
}

// TestPoolShutdownIsIdempotent protege contra um panic de fechamento
// duplo, já que vários caminhos de desligamento podem rodar.
func TestPoolShutdownIsIdempotent(test *testing.T) {
	requestContext := context.Background()
	store := newStoreFixture(test)

	pool := NewPool(store, DefaultOptions(8, 1))

	for index := 0; index < 3; index++ {
		if failure := pool.Shutdown(requestContext); failure != nil {
			test.Fatalf("Shutdown() call %d failed: %v", index+1, failure)
		}
	}
}

// blockingWriter segura toda gravação até release ser fechado, para que um
// teste possa encher a fila atrás de um worker ocupado.
type blockingWriter struct {
	release chan struct{}
	started chan struct{}
	once    sync.Once

	mutex   sync.Mutex
	written []models.Message
}

func (writer *blockingWriter) InsertMessages(requestContext context.Context, messages []models.Message) ([]models.Message, error) {
	writer.once.Do(func() { close(writer.started) })
	<-writer.release

	writer.mutex.Lock()
	defer writer.mutex.Unlock()
	writer.written = append(writer.written, messages...)

	stored := make([]models.Message, len(messages))
	for index, message := range messages {
		message.ID = int64(len(writer.written) - len(messages) + index + 1)
		stored[index] = message
	}
	return stored, nil
}

// TestPoolFullQueueAppliesBackpressure cobre a Fase 6: com a fila cheia,
// Enqueue espera até EnqueueWait e então falha em vez de descartar a
// mensagem em silêncio, e tudo o que ele aceitou ainda é gravado quando o
// gravador se recupera.
func TestPoolFullQueueAppliesBackpressure(test *testing.T) {
	writer := &blockingWriter{release: make(chan struct{}), started: make(chan struct{})}

	pool := NewPool(writer, Options{
		Workers:     1,
		QueueSize:   1,
		BatchSize:   1,
		FlushEvery:  time.Hour,
		EnqueueWait: 50 * time.Millisecond,
	})

	newMessage := func(count int) models.Message {
		return models.Message{ConversationID: 1, Sequence: int64(count), SenderID: 1,
			ClientID: fmt.Sprintf("full-%d", count), Body: "x", CreatedAt: time.Now().UTC()}
	}
	requestContext := context.Background()

	// A primeira mensagem é pega pelo worker, que então bloqueia.
	if _, failure := pool.Enqueue(requestContext, newMessage(1)); failure != nil {
		test.Fatalf("Enqueue(1) failed: %v", failure)
	}
	<-writer.started

	// A segunda ocupa a única vaga da fila.
	if _, failure := pool.Enqueue(requestContext, newMessage(2)); failure != nil {
		test.Fatalf("Enqueue(2) failed: %v", failure)
	}

	// A terceira não tem para onde ir: precisa esperar e então falhar.
	start := time.Now()
	if _, failure := pool.Enqueue(requestContext, newMessage(3)); failure == nil {
		test.Fatal("Enqueue(3) succeeded on a full queue; want an error")
	}
	if waited := time.Since(start); waited < 40*time.Millisecond {
		test.Errorf("Enqueue(3) gave up after %s; want it to wait about EnqueueWait (50ms)", waited)
	}

	close(writer.release)

	shutdownContext, cancel := context.WithTimeout(requestContext, 5*time.Second)
	defer cancel()
	if failure := pool.Shutdown(shutdownContext); failure != nil {
		test.Fatalf("Shutdown() failed: %v", failure)
	}

	writer.mutex.Lock()
	defer writer.mutex.Unlock()
	if got, want := len(writer.written), 2; got != want {
		test.Errorf("messages written: got %d, want %d (both accepted messages)", got, want)
	}
}
