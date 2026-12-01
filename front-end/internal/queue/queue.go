package queue

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
)

// Store é onde a fila persiste as mensagens pendentes (o cache SQLite na aplicação), para que elas sobrevivam ao
// fechamento do app.
type Store interface {
	// EnqueueSend grava a mensagem como pending e a coloca na fila, atomicamente.
	EnqueueSend(requestContext context.Context, message api.Message) error
	// RemoveSend tira a mensagem da fila.
	RemoveSend(requestContext context.Context, clientID string) error
	// PendingSends devolve a fila na ordem de enfileiramento.
	PendingSends(requestContext context.Context) ([]api.Message, error)
}

// Sender envia uma mensagem ao servidor (message.send). Devolve erro se não for possível agora (ex.: sem conexão);
// a mensagem continua na fila e é tentada de novo depois.
type Sender func(message api.Message) error

// Options ajusta os tempos da fila. Valores zero usam os padrões.
type Options struct {
	AckTimeout    time.Duration // tempo sem ACK até reenviar (padrão 10s)
	CheckInterval time.Duration // frequência da verificação de reenvio (padrão 2s)
}

// Queue guarda as mensagens enviadas até o ACK do servidor e as (re)envia na ordem original. Reenviar é seguro:
// o servidor descarta duplicatas pelo client_id e devolve o mesmo ACK.
type Queue struct {
	store   Store
	send    Sender
	options Options
	now     func() time.Time

	// mutex serializa os envios (mantém a ordem) e protege sentAt.
	mutex sync.Mutex
	// sentAt guarda quando cada mensagem foi enviada pela última vez nesta conexão.
	sentAt map[string]time.Time
}

// New cria a fila.
func New(store Store, send Sender, options Options) *Queue {
	if options.AckTimeout == 0 {
		options.AckTimeout = 10 * time.Second
	}
	if options.CheckInterval == 0 {
		options.CheckInterval = 2 * time.Second
	}
	return &Queue{store: store, send: send, options: options, now: time.Now, sentAt: map[string]time.Time{}}
}

// Add persiste a mensagem na fila e tenta enviar tudo o que ainda não foi enviado, na ordem.
func (sendQueue *Queue) Add(requestContext context.Context, message api.Message) error {
	sendQueue.mutex.Lock()
	defer sendQueue.mutex.Unlock()
	if failure := sendQueue.store.EnqueueSend(requestContext, message); failure != nil {
		return failure
	}
	sendQueue.flush(requestContext, false)
	return nil
}

// Ack remove a mensagem confirmada pelo servidor.
func (sendQueue *Queue) Ack(requestContext context.Context, clientID string) error {
	return sendQueue.remove(requestContext, clientID)
}

// Fail remove a mensagem recusada definitivamente pelo servidor (ex.: não é mais membro da conversa).
func (sendQueue *Queue) Fail(requestContext context.Context, clientID string) error {
	return sendQueue.remove(requestContext, clientID)
}

func (sendQueue *Queue) remove(requestContext context.Context, clientID string) error {
	sendQueue.mutex.Lock()
	defer sendQueue.mutex.Unlock()
	delete(sendQueue.sentAt, clientID)
	return sendQueue.store.RemoveSend(requestContext, clientID)
}

// ResendAll reenvia a fila inteira na ordem original. Chamada após cada (re)conexão: o que foi enviado pela conexão
// anterior pode não ter chegado.
func (sendQueue *Queue) ResendAll(requestContext context.Context) {
	sendQueue.mutex.Lock()
	defer sendQueue.mutex.Unlock()
	sendQueue.sentAt = map[string]time.Time{}
	sendQueue.flush(requestContext, false)
}

// RetryDue reenvia as mensagens sem ACK há mais de AckTimeout e as que ainda não foram enviadas.
func (sendQueue *Queue) RetryDue(requestContext context.Context) {
	sendQueue.mutex.Lock()
	defer sendQueue.mutex.Unlock()
	sendQueue.flush(requestContext, true)
}

// Run verifica periodicamente os reenvios até requestContext ser cancelado.
func (sendQueue *Queue) Run(requestContext context.Context) {
	ticker := time.NewTicker(sendQueue.options.CheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			sendQueue.RetryDue(requestContext)
		case <-requestContext.Done():
			return
		}
	}
}

// flush envia, na ordem da fila, as mensagens nunca enviadas (e, com overdue, as sem ACK há mais de AckTimeout).
// Para na primeira falha, para que uma mensagem posterior não passe à frente de uma anterior. Exige sendQueue.mutex.
func (sendQueue *Queue) flush(requestContext context.Context, overdue bool) {
	pending, failure := sendQueue.store.PendingSends(requestContext)
	if failure != nil {
		if requestContext.Err() == nil {
			log.Printf("fila: ler pendentes: %v", failure)
		}
		return
	}
	now := sendQueue.now()
	for _, message := range pending {
		last, sent := sendQueue.sentAt[message.ClientID]
		if sent && !(overdue && now.Sub(last) >= sendQueue.options.AckTimeout) {
			continue
		}
		if failure := sendQueue.send(message); failure != nil {
			return
		}
		sendQueue.sentAt[message.ClientID] = now
	}
}
