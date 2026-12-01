package client

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/metrics"
	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/protocol"
)

// writeTimeout limita cada escrita no WebSocket.
const writeTimeout = 5 * time.Second

// receiptFlushInterval agrupa os recibos antes de enviá-los. Recibos são
// cumulativos (up_to_sequence), então basta o maior de cada conversa.
const receiptFlushInterval = 50 * time.Millisecond

// UserConversation é uma conversa do ponto de vista de um usuário;
// Recipients são os ids dos outros membros.
type UserConversation struct {
	ID         int64
	Kind       string
	Recipients []int64
}

// User é um usuário simulado com uma conexão WebSocket.
type User struct {
	ID            int64
	Token         string
	Conversations []UserConversation

	connection *websocket.Conn
	writeMutex sync.Mutex // leitor (recibos) e enviador escrevem na mesma conexão
	closing    atomic.Bool
	done       chan struct{}
	recorder   *metrics.Recorder
	receipts   bool

	// O leitor só anota o maior sequence por conversa; receiptWriter envia.
	receiptMutex   sync.Mutex
	pendingReceipt map[int64]int64
	receiptWake    chan struct{}
}

// Connect abre /ws autenticado e inicia a goroutine leitora.
func (user *User) Connect(requestContext context.Context, wsURL string, recorder *metrics.Recorder, receipts bool) error {
	connection, _, failure := websocket.Dial(requestContext, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + user.Token}},
	})
	if failure != nil {
		return failure
	}
	connection.SetReadLimit(1 << 20)
	user.connection, user.recorder, user.receipts = connection, recorder, receipts
	user.done = make(chan struct{})
	user.pendingReceipt = map[int64]int64{}
	user.receiptWake = make(chan struct{}, 1)
	go user.readLoop()
	if receipts {
		go user.receiptWriter()
	}
	return nil
}

// Send publica uma mensagem nova na conversa e a registra no coletor.
//
// requestContext só decide se o envio começa: a escrita usa um contexto próprio, porque
// o coder/websocket fecha a conexão inteira quando o contexto de uma escrita
// em andamento acaba. O instante do envio é marcado depois de obter a vez de
// escrever, para a espera local não contar como latência do servidor.
func (user *User) Send(requestContext context.Context, conversation UserConversation, recorder *metrics.Recorder) error {
	if failure := requestContext.Err(); failure != nil {
		return failure
	}
	clientID := uuid.NewString()
	envelope, failure := protocol.NewEnvelope(protocol.TypeMessageSend, protocol.SendPayload{
		ClientID: clientID, ConversationID: conversation.ID, Body: "carga " + clientID,
	})
	if failure != nil {
		return failure
	}
	return user.write(envelope, func() {
		recorder.Sent(clientID, conversation.ID, conversation.Kind, user.ID, conversation.Recipients, time.Now())
	})
}

// Close encerra a conexão sem contar como desconexão e espera o leitor sair.
func (user *User) Close() {
	if user.connection == nil || !user.closing.CompareAndSwap(false, true) {
		return
	}
	user.writeMutex.Lock()
	_ = user.connection.Close(websocket.StatusNormalClosure, "fim do teste")
	user.writeMutex.Unlock()
	<-user.done
}

// write envia um frame; beforeWrite (se não nil) roda já com a vez de escrever.
func (user *User) write(envelope protocol.Envelope, beforeWrite func()) error {
	data, failure := json.Marshal(envelope)
	if failure != nil {
		return failure
	}
	requestContext, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	user.writeMutex.Lock()
	defer user.writeMutex.Unlock()
	if beforeWrite != nil {
		beforeWrite()
	}
	return user.connection.Write(requestContext, websocket.MessageText, data)
}

// readLoop drena a conexão sem parar: o servidor derruba clientes lentos.
func (user *User) readLoop() {
	defer close(user.done)
	requestContext := context.Background()
	for {
		_, data, failure := user.connection.Read(requestContext)
		if failure != nil {
			user.lost()
			return
		}
		timestamp := time.Now()
		var envelope protocol.Envelope
		if failure := json.Unmarshal(data, &envelope); failure != nil {
			user.recorder.Error("invalid_frame")
			continue
		}
		switch envelope.Type {
		case protocol.TypeMessageAck:
			var ack protocol.AckPayload
			if json.Unmarshal(envelope.Data, &ack) == nil {
				user.recorder.Acked(ack.ClientID, timestamp)
			}
		case protocol.TypeMessageNew:
			var message protocol.Message
			if json.Unmarshal(envelope.Data, &message) != nil {
				user.recorder.Error("invalid_frame")
				continue
			}
			user.recorder.Received(user.ID, message, timestamp)
			if user.receipts && message.SenderID != user.ID {
				user.queueReceipt(message)
			}
		case protocol.TypeMessageStatus:
			var status protocol.StatusPayload
			if json.Unmarshal(envelope.Data, &status) == nil {
				user.recorder.Status(status.Status)
			}
		case protocol.TypeError:
			var errorPayload protocol.ErrorPayload
			if json.Unmarshal(envelope.Data, &errorPayload) == nil {
				user.recorder.Error(errorPayload.Code)
			}
		case protocol.TypeServerShutdown:
			user.lost()
			_ = user.connection.CloseNow()
			return
		}
	}
}

// lost conta a desconexão, exceto quando o próprio teste fechou a conexão.
func (user *User) lost() {
	if user.closing.CompareAndSwap(false, true) {
		user.recorder.Disconnected(user.ID)
	}
}

// queueReceipt anota o recibo sem bloquear o leitor.
func (user *User) queueReceipt(message protocol.Message) {
	user.receiptMutex.Lock()
	if message.Sequence > user.pendingReceipt[message.ConversationID] {
		user.pendingReceipt[message.ConversationID] = message.Sequence
	}
	user.receiptMutex.Unlock()
	select {
	case user.receiptWake <- struct{}{}:
	default:
	}
}

// receiptWriter envia os recibos agrupados até a conexão acabar.
func (user *User) receiptWriter() {
	for {
		select {
		case <-user.done:
			return
		case <-user.receiptWake:
		}
		select {
		case <-user.done:
			return
		case <-time.After(receiptFlushInterval):
		}
		user.receiptMutex.Lock()
		batch := user.pendingReceipt
		user.pendingReceipt = map[int64]int64{}
		user.receiptMutex.Unlock()
		for conversationID, sequence := range batch {
			payload := protocol.ReceiptPayload{ConversationID: conversationID, UpToSequence: sequence}
			for _, kind := range []string{protocol.TypeMessageDelivered, protocol.TypeMessageRead} {
				envelope, _ := protocol.NewEnvelope(kind, payload)
				if failure := user.write(envelope, nil); failure != nil {
					if !user.closing.Load() {
						user.recorder.Error("receipt_failed")
					}
					return
				}
			}
		}
	}
}
