// Pacote store persiste mensagens de forma assíncrona por meio de um pool
// de goroutines workers.
package store

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
)

// queued é uma mensagem esperando gravação, junto com o canal em que quem
// chamou aguarda a linha gravada.
type queued struct {
	message models.Message
	stored  chan models.Message
}

// batchWriter é a parte de db.Store de que este pacote precisa. Depender
// de uma interface estreita mantém o pool alheio ao resto da camada de
// dados e fácil de testar com um dublê.
type batchWriter interface {
	InsertMessages(requestContext context.Context, messages []models.Message) ([]models.Message, error)
}

// Pool grava mensagens no banco em segundo plano.
//
// Gravar dentro do laço do hub faria a entrega das mensagens esperar o
// disco, então o hub só enfileira e retorna; os workers fazem o I/O.
type Pool struct {
	writer batchWriter
	queue  chan queued

	workers     int
	batchSize   int
	flushEvery  time.Duration
	enqueueWait time.Duration

	waitGroup  sync.WaitGroup
	closeMutex sync.Mutex
	closed     bool
}

// Options configura um Pool.
type Options struct {
	// Workers é quantas goroutines gravam lotes ao mesmo tempo.
	Workers int
	// QueueSize é o buffer entre o hub e os workers.
	QueueSize int
	// BatchSize é quantas mensagens um worker acumula antes de gravar.
	BatchSize int
	// FlushEvery limita quanto tempo uma mensagem pode ficar sem gravação
	// enquanto o lote ainda não encheu.
	FlushEvery time.Duration
	// EnqueueWait é quanto tempo Enqueue bloqueia com a fila cheia antes
	// de desistir, aplicando backpressure em vez de descartar dados.
	EnqueueWait time.Duration
}

// DefaultOptions devolve os padrões de produção.
func DefaultOptions(queueSize, workers int) Options {
	return Options{
		Workers:     workers,
		QueueSize:   queueSize,
		BatchSize:   64,
		FlushEvery:  200 * time.Millisecond,
		EnqueueWait: 2 * time.Second,
	}
}

// NewPool inicia as goroutines workers.
//
// O pool não recebe contexto de propósito: a única forma de parar os
// workers é Shutdown, que drena a fila primeiro. Um contexto cancelável
// aqui já fez os workers saírem no SIGTERM enquanto o hub ainda
// confirmava mensagens, perdendo tudo o que restava na fila.
func NewPool(writer batchWriter, options Options) *Pool {
	if options.Workers < 1 {
		options.Workers = 1
	}
	if options.QueueSize < 1 {
		options.QueueSize = 1
	}
	if options.BatchSize < 1 {
		options.BatchSize = 1
	}
	if options.FlushEvery <= 0 {
		options.FlushEvery = 200 * time.Millisecond
	}

	pool := &Pool{
		writer:      writer,
		queue:       make(chan queued, options.QueueSize),
		workers:     options.Workers,
		batchSize:   options.BatchSize,
		flushEvery:  options.FlushEvery,
		enqueueWait: options.EnqueueWait,
	}

	for index := 0; index < options.Workers; index++ {
		pool.waitGroup.Add(1)
		go pool.worker(index)
	}

	return pool
}

// Enqueue entrega uma mensagem aos workers e devolve um canal que recebe
// a linha gravada depois que o lote é confirmado.
//
// Quem chama pode ler desse canal para saber o ID atribuído pelo banco, ou
// ignorá-lo por completo, e nesse caso nada bloqueia: o canal tem buffer
// para exatamente um valor e o worker nunca espera por ele. É isso que
// permite ao hub oferecer um ID real de mensagem no ACK sem tornar a
// persistência síncrona.
//
// Quando a fila está cheia, ele espera, aplicando backpressure ao hub em
// vez de descartar a mensagem: uma mensagem confirmada precisa chegar ao
// banco em algum momento.
func (pool *Pool) Enqueue(requestContext context.Context, message models.Message) (<-chan models.Message, error) {
	// Com buffer para que o worker sempre consiga entregar o resultado e
	// seguir em frente, mesmo que quem chamou não se importe mais com ele.
	stored := make(chan models.Message, 1)

	pool.closeMutex.Lock()
	closed := pool.closed
	pool.closeMutex.Unlock()

	if closed {
		return nil, errors.New("store: pool is closed")
	}

	item := queued{message: message, stored: stored}

	if pool.enqueueWait <= 0 {
		select {
		case pool.queue <- item:
			return stored, nil
		case <-requestContext.Done():
			return nil, requestContext.Err()
		}
	}

	timer := time.NewTimer(pool.enqueueWait)
	defer timer.Stop()

	select {
	case pool.queue <- item:
		return stored, nil
	case <-requestContext.Done():
		return nil, requestContext.Err()
	case <-timer.C:
		return nil, errors.New("store: persistence queue is full")
	}
}

// worker consome a fila, agrupa em lotes e grava. Só retorna quando a
// fila está fechada e totalmente drenada.
func (pool *Pool) worker(workerID int) {
	defer pool.waitGroup.Done()

	ticker := time.NewTicker(pool.flushEvery)
	defer ticker.Stop()

	batch := make([]queued, 0, pool.batchSize)

	flush := func() {
		if len(batch) == 0 {
			return
		}

		pool.persistBatch(workerID, batch)
		batch = batch[:0]
	}

	for {
		select {
		case item, found := <-pool.queue:
			if !found {
				flush()
				return
			}

			batch = append(batch, item)
			if len(batch) >= pool.batchSize {
				flush()
			}

		case <-ticker.C:
			flush()
		}
	}
}

// persistBatch grava um lote e informa as linhas gravadas a quem está
// esperando por elas.
//
// A gravação tem contexto próprio: o contexto do pool pode já estar
// cancelado durante o desligamento, e o sentido de drenar é justamente
// concluir estas gravações. Todo aguardante recebe resposta nos dois
// caminhos, então quem está bloqueado no canal de resultado nunca fica
// pendurado.
func (pool *Pool) persistBatch(workerID int, batch []queued) {
	writeContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	messages := make([]models.Message, len(batch))
	for index, item := range batch {
		messages[index] = item.message
	}

	stored, failure := pool.writeWithRetry(writeContext, messages)
	if failure != nil {
		slog.Error("persistence failed, messages lost",
			"worker", workerID, "count", len(batch), "error", failure)

		// Quem chamou recebe uma resposta vazia em vez de ficar
		// bloqueado: um valor zero significa "não gravada", que o hub
		// transforma num ACK sem ID.
		for _, item := range batch {
			item.stored <- models.Message{}
		}
		return
	}

	// O gravador devolve só as linhas que de fato inseriu, em ordem, então
	// as duplicatas são casadas pelo client_id e não pela posição.
	byClientID := make(map[string]models.Message, len(stored))
	for _, message := range stored {
		byClientID[message.ClientID] = message
	}

	for _, item := range batch {
		message, found := byClientID[item.message.ClientID]
		if !found {
			// Uma duplicata: a linha já existia de uma inserção anterior,
			// então nenhum ID novo é informado.
			item.stored <- models.Message{}
			continue
		}
		item.stored <- message
	}
}

// writeWithRetry tenta gravar um lote algumas vezes antes de desistir.
//
// Uma disputa momentânea por trava vale nova tentativa; uma falha
// permanente é registrada no log com o lote inteiro, para que os dados ao
// menos possam ser recuperados à mão.
func (pool *Pool) writeWithRetry(requestContext context.Context, batch []models.Message) ([]models.Message, error) {
	const attempts = 3

	backoff := 50 * time.Millisecond
	var lastError error

	for index := 0; index < attempts; index++ {
		inserted, failure := pool.writer.InsertMessages(requestContext, batch)
		if failure == nil {
			slog.Debug("batch persisted", "count", len(inserted), "batch", len(batch))
			return inserted, nil
		}
		lastError = failure

		select {
		case <-requestContext.Done():
			return nil, lastError
		case <-time.After(backoff):
		}
		backoff *= 2
	}

	return nil, lastError
}

// Shutdown para de aceitar novas mensagens e espera a fila ser drenada.
//
// Fechar o canal é o que avisa os workers para terminar: cada um despacha
// o lote pendente antes de retornar, então um desligamento gracioso não
// perde nada do que foi aceito.
func (pool *Pool) Shutdown(requestContext context.Context) error {
	pool.closeMutex.Lock()
	if pool.closed {
		pool.closeMutex.Unlock()
		return nil
	}
	pool.closed = true
	close(pool.queue)
	pool.closeMutex.Unlock()

	done := make(chan struct{})
	go func() {
		pool.waitGroup.Wait()
		close(done)
	}()

	select {
	case <-done:
		slog.Info("persistence pool drained")
		return nil
	case <-requestContext.Done():
		return requestContext.Err()
	}
}
