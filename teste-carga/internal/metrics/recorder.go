package metrics

import (
	"sync"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/protocol"
)

// Bucket conta os eventos de um segundo do teste, a partir do início.
type Bucket struct {
	Second    int `json:"second"`
	Sent      int `json:"sent"`
	Acked     int `json:"acked"`
	Delivered int `json:"delivered"`
}

// Summary é o resultado consolidado de uma execução.
type Summary struct {
	Sent               int            `json:"sent"`
	Acked              int            `json:"acked"`
	MissingAcks        int            `json:"missing_acks"`
	ExpectedDeliveries int            `json:"expected_deliveries"`
	Delivered          int            `json:"delivered"`
	MissingDeliveries  int            `json:"missing_deliveries"`
	Duplicates         int            `json:"duplicates"`
	OrderViolations    int            `json:"order_violations"`
	Disconnects        int            `json:"disconnects"`
	Ack                Latency        `json:"ack"`
	DeliveryDirect     Latency        `json:"delivery_direct"`
	DeliveryGroup      Latency        `json:"delivery_group"`
	Errors             map[string]int `json:"errors"`
	Statuses           map[string]int `json:"statuses"`
	Timeline           []Bucket       `json:"timeline"`
}

// pending é o rastro de uma mensagem enviada.
type pending struct {
	kind       string
	sentAt     time.Time
	acked      bool
	recipients map[int64]bool // true quando o destinatário já recebeu
}

type userConversation struct {
	user, conversation int64
}

// Recorder é seguro para uso concorrente. Toda operação é curta e só segura
// o mutex, para que o leitor de cada conexão nunca fique bloqueado.
type Recorder struct {
	mutex sync.Mutex
	start time.Time

	messages     map[string]*pending
	lastSequence map[userConversation]int64

	sent, acked, delivered int
	duplicates, outOfOrder int
	disconnects            int
	ack, direct, group     []time.Duration
	errors, statuses       map[string]int
	timeline               []Bucket
}

// NewRecorder cria um coletor; start é a origem da linha do tempo.
func NewRecorder(start time.Time) *Recorder {
	return &Recorder{
		start:        start,
		messages:     map[string]*pending{},
		lastSequence: map[userConversation]int64{},
		errors:       map[string]int{},
		statuses:     map[string]int{},
	}
}

// bucket devolve o balde do instante at, criando os que faltarem.
func (recorder *Recorder) bucket(timestamp time.Time) *Bucket {
	second := int(timestamp.Sub(recorder.start) / time.Second)
	if second < 0 {
		second = 0
	}
	for len(recorder.timeline) <= second {
		recorder.timeline = append(recorder.timeline, Bucket{Second: len(recorder.timeline)})
	}
	return &recorder.timeline[second]
}

// Sent registra um envio. recipients não inclui o remetente.
func (recorder *Recorder) Sent(clientID string, conversation int64, kind string, sender int64, recipients []int64, timestamp time.Time) {
	pendingMessage := &pending{kind: kind, sentAt: timestamp, recipients: make(map[int64]bool, len(recipients))}
	for _, recipientID := range recipients {
		if recipientID != sender {
			pendingMessage.recipients[recipientID] = false
		}
	}
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()
	recorder.messages[clientID] = pendingMessage
	recorder.sent++
	recorder.bucket(timestamp).Sent++
}

// Acked registra o ACK do servidor; client_id desconhecido é ignorado.
func (recorder *Recorder) Acked(clientID string, timestamp time.Time) {
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()
	pendingMessage, found := recorder.messages[clientID]
	if !found || pendingMessage.acked {
		return
	}
	pendingMessage.acked = true
	recorder.acked++
	recorder.ack = append(recorder.ack, timestamp.Sub(pendingMessage.sentAt))
	recorder.bucket(timestamp).Acked++
}

// Received registra um message.new recebido pelo usuário user. O eco para o
// próprio remetente e mensagens de outras execuções são ignorados.
func (recorder *Recorder) Received(userID int64, message protocol.Message, timestamp time.Time) {
	if message.SenderID == userID {
		return
	}
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()
	pendingMessage, found := recorder.messages[message.ClientID]
	if !found {
		return
	}
	got, expected := pendingMessage.recipients[userID]
	if !expected {
		return
	}
	if got {
		recorder.duplicates++
		return
	}
	pendingMessage.recipients[userID] = true

	key := userConversation{userID, message.ConversationID}
	if last, seen := recorder.lastSequence[key]; seen && message.Sequence <= last {
		recorder.outOfOrder++
	} else {
		recorder.lastSequence[key] = message.Sequence
	}

	recorder.delivered++
	latency := timestamp.Sub(pendingMessage.sentAt)
	if pendingMessage.kind == "group" {
		recorder.group = append(recorder.group, latency)
	} else {
		recorder.direct = append(recorder.direct, latency)
	}
	recorder.bucket(timestamp).Delivered++
}

// Error conta um frame de erro (ou falha local) pelo código.
func (recorder *Recorder) Error(code string) {
	recorder.mutex.Lock()
	recorder.errors[code]++
	recorder.mutex.Unlock()
}

// Status conta um message.status recebido.
func (recorder *Recorder) Status(status string) {
	recorder.mutex.Lock()
	recorder.statuses[status]++
	recorder.mutex.Unlock()
}

// Disconnected conta uma conexão perdida fora do encerramento normal.
func (recorder *Recorder) Disconnected(userID int64) {
	recorder.mutex.Lock()
	recorder.disconnects++
	recorder.mutex.Unlock()
}

// Finalize consolida tudo o que foi registrado até agora.
func (recorder *Recorder) Finalize() Summary {
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()

	summary := Summary{
		Sent:            recorder.sent,
		Acked:           recorder.acked,
		Delivered:       recorder.delivered,
		Duplicates:      recorder.duplicates,
		OrderViolations: recorder.outOfOrder,
		Disconnects:     recorder.disconnects,
		Ack:             Summarize(recorder.ack),
		DeliveryDirect:  Summarize(recorder.direct),
		DeliveryGroup:   Summarize(recorder.group),
		Errors:          map[string]int{},
		Statuses:        map[string]int{},
		Timeline:        append([]Bucket{}, recorder.timeline...),
	}
	for _, pendingMessage := range recorder.messages {
		if !pendingMessage.acked {
			summary.MissingAcks++
		}
		summary.ExpectedDeliveries += len(pendingMessage.recipients)
	}
	summary.MissingDeliveries = summary.ExpectedDeliveries - summary.Delivered
	for key, value := range recorder.errors {
		summary.Errors[key] = value
	}
	for key, value := range recorder.statuses {
		summary.Statuses[key] = value
	}
	return summary
}
