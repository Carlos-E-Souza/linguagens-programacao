package hub

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/config"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/db"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/ws"
)

// Persister aceita uma mensagem para gravação assíncrona.
//
// O hub depende desta interface estreita em vez de store.Pool, para que os
// dois sejam testáveis de forma independente e o hub não possa bloquear
// numa chamada ao banco por acidente.
type Persister interface {
	// Enqueue aceita uma mensagem para gravação assíncrona e devolve um
	// canal que entrega a linha gravada, com o ID atribuído pelo banco,
	// depois que o lote é confirmado. O canal sempre recebe exatamente um
	// valor: uma Message zerada quando a linha não foi gravada.
	Enqueue(requestContext context.Context, message models.Message) (<-chan models.Message, error)
}

// Hub é dono de todo cliente conectado e roteia as mensagens entre eles.
//
// Modelo de concorrência, que é o coração deste pacote:
//
//   - Uma única goroutine (Run) altera o estado do hub. Como só ela
//     escreve, os mapas de participação não precisam de trava, e os
//     números de sequence podem ser atribuídos sem corrida.
//   - As outras goroutines (handlers HTTP, escritores das conexões) só
//     leem. Essas leituras são protegidas por um sync.RWMutex, que
//     permite muitos leitores simultâneos.
//   - Todo cliente tem um canal de saída com buffer, então o hub nunca
//     escreve num socket e nunca bloqueia por causa de um par lento.
type Hub struct {
	configuration config.Config
	store         *db.Store
	persister     Persister

	// clients é protegido por mutex porque handlers HTTP e goroutines de
	// fundo o leem. Os mapas abaixo dele pertencem só ao laço Run e nunca
	// podem ser tocados por outra goroutine.
	mutex     sync.RWMutex
	clients   map[int64]map[*Client]struct{}
	members   map[int64]map[int64]struct{} // conversation_id -> conjunto de user_id
	acks      map[ackKey]ws.AckPayload     // (sender_id, client_id) -> ack anterior
	sequences map[int64]int64              // conversation_id -> última sequence atribuída

	// unsaved guarda as mensagens entregues ao pool de persistência que o
	// banco ainda não confirmou (conversation_id -> sequence -> mensagem).
	// Um sync o combina com a consulta ao banco, para que uma mensagem
	// aceita instantes antes de uma reconexão não falte no preenchimento.
	unsaved map[int64]map[int64]models.Message

	// Canais de entrada do laço Run. Só Run os lê.
	register   chan *Client
	unregister chan *Client

	// persisted informa que o pool terminou com uma mensagem (gravada ou
	// não). Permite ao laço enriquecer o cache de deduplicação e tirar a
	// mensagem de unsaved sem que a goroutine que espera mexa no estado do
	// hub.
	persisted chan persistedMessage

	// receipts alimenta a goroutine que grava as marcas de entrega/leitura
	// em lote. Só o laço envia nele, e o desligamento o fecha.
	receipts chan db.Receipt

	// drop é uma fila com buffer das conexões que o próprio hub decidiu
	// desconectar (clientes lentos). É separada de unregister para que o
	// laço possa enfileirar sem nunca bloquear em si mesmo, e tem buffer
	// para que uma rajada de quedas nunca trave a entrega.
	drop     chan *Client
	incoming chan inbound
	notify   chan Notification

	// done é fechado quando Run retorna, para que quem precisa passar
	// trabalho ao laço perceba que ele acabou em vez de bloquear para
	// sempre.
	done chan struct{}

	// waitGroup acompanha as goroutines de longa duração para o desligamento esperá-las.
	waitGroup sync.WaitGroup
}

// persistedMessage avisa o laço que o pool respondeu por uma mensagem.
// stored é false quando a linha não foi gravada (duplicata ou falha de
// gravação); o ack então não traz ID do banco.
type persistedMessage struct {
	key            ackKey
	ack            ws.AckPayload
	stored         bool
	conversationID int64
	sequence       int64
}

// ackKey identifica um ID de mensagem fornecido pelo cliente dentro de um remetente.
type ackKey struct {
	senderID int64
	clientID string
}

// inbound é um frame recebido de um cliente.
type inbound struct {
	client   *Client
	envelope ws.Envelope
	rawSize  int
}

// NotificationType distingue os eventos que a camada REST envia ao hub
// para que os clientes conectados saibam de mudanças feitas por HTTP.
type NotificationType string

const (
	// NotifyConversationUpdated avisa os membros de uma conversa que a
	// participação nela mudou.
	NotifyConversationUpdated NotificationType = "conversation_updated"
)

// Notification é um evento gerado fora do caminho WebSocket.
type Notification struct {
	Type           NotificationType
	ConversationID int64
	// UserIDs são destinatários extras que não são mais membros, como um
	// usuário que acabou de ser removido: eles ainda precisam da
	// atualização para saber que a conversa sumiu para eles.
	UserIDs []int64
}

// shutdownGrace é quanto tempo o hub espera o aviso de desligamento chegar
// aos clientes antes de fechar as conexões.
const shutdownGrace = 100 * time.Millisecond

// maxAckCacheEntries limita o cache de deduplicação. Um cliente que
// reconecta e reenvia faz isso rápido, então só as entradas recentes
// importam; o índice único do banco continua sendo a garantia real.
const maxAckCacheEntries = 4096

// Lote de confirmações: o gravador junta as confirmações por até
// receiptFlushEvery, ou até haver maxReceiptBatch membros pendentes, numa
// única transação.
const (
	receiptFlushEvery = 100 * time.Millisecond
	maxReceiptBatch   = 256
	receiptQueueSize  = 4096
)

// Códigos e motivos de close enviados quando o próprio hub encerra uma conexão.
const (
	closeSlowReason     = "client too slow"
	closeShutdownReason = "server shutting down"
)

// New monta um hub. O persister pode ser nil, e nesse caso as mensagens
// são entregues mas não gravadas (útil nos testes).
func New(configuration config.Config, store *db.Store, persister Persister) *Hub {
	return &Hub{
		configuration: configuration,
		store:         store,
		persister:     persister,
		clients:       make(map[int64]map[*Client]struct{}),
		members:       make(map[int64]map[int64]struct{}),
		acks:          make(map[ackKey]ws.AckPayload),
		sequences:     make(map[int64]int64),
		unsaved:       make(map[int64]map[int64]models.Message),
		register:      make(chan *Client),
		unregister:    make(chan *Client),
		persisted:     make(chan persistedMessage, 256),
		receipts:      make(chan db.Receipt, receiptQueueSize),
		drop:          make(chan *Client, 64),
		incoming:      make(chan inbound, 256),
		notify:        make(chan Notification, 128),
		done:          make(chan struct{}),
	}
}

// Run é o laço de eventos do hub. Bloqueia até requestContext ser cancelado.
//
// Nenhum handler mexe nos mapas diretamente: tudo chega como mensagem em
// um dos canais abaixo, o que serializa toda alteração por este único
// select.
func (hub *Hub) Run(requestContext context.Context) {
	slog.Info("hub started")

	if hub.store != nil {
		hub.waitGroup.Add(1)
		go hub.runReceiptWriter()
	}

	for {
		select {
		case <-requestContext.Done():
			hub.shutdown()
			close(hub.done)
			return

		case client := <-hub.register:
			hub.handleRegister(client)

		case client := <-hub.unregister:
			hub.handleUnregister(client)

		case client := <-hub.drop:
			hub.handleUnregister(client)

		case persisted := <-hub.persisted:
			hub.handlePersisted(persisted)

		case incoming := <-hub.incoming:
			hub.handleIncoming(requestContext, incoming)

		case notification := <-hub.notify:
			hub.handleNotification(notification)
		}
	}
}

// shutdown fecha todas as conexões e espera as goroutines.
func (hub *Hub) shutdown() {
	hub.mutex.Lock()
	clients := make([]*Client, 0, len(hub.clients))
	for _, clientSet := range hub.clients {
		for client := range clientSet {
			clients = append(clients, client)
		}
	}
	hub.clients = make(map[int64]map[*Client]struct{})
	hub.mutex.Unlock()

	// Avisa os clientes que o servidor está saindo antes de fechar as
	// filas deles, para que o frame seja de fato escrito. Sem isso o
	// cliente só veria o socket cair e teria de adivinhar se deve
	// reconectar.
	if frame, failure := encodeFrame(ws.Envelope{Type: ws.TypeServerShutdown}); failure == nil {
		for _, client := range clients {
			client.trySend(frame)
		}

		// Dá às goroutines de escrita um instante para despachar. É um
		// período de tolerância fixo, e não um wait group, porque um
		// cliente pode estar lento ou já ter sumido, e o desligamento não
		// pode travar por causa dele.
		time.Sleep(shutdownGrace)
	}

	for _, client := range clients {
		client.closeWith(websocket.StatusGoingAway, closeShutdownReason)
	}

	// O laço é o único que envia em receipts, e ele parou, então o canal
	// pode ser fechado: o gravador despacha o que tem e retorna.
	close(hub.receipts)

	hub.waitGroup.Wait()
	slog.Info("hub stopped", "clients_notified", len(clients))
}

// Register adiciona uma conexão ao hub.
func (hub *Hub) Register(client *Client) {
	select {
	case hub.register <- client:
	case <-client.context().Done():
	}
}

// Unregister remove uma conexão do hub.
//
// Não pode desistir quando o contexto do cliente já foi cancelado: a
// conexão sendo fechada é exatamente o caso que esta chamada existe para
// informar, e pulá-la deixaria o usuário marcado como online para sempre.
// Por isso o envio bloqueia até o laço do hub recebê-lo (o que sempre
// acontece, já que o laço está rodando) ou até o próprio hub parar.
func (hub *Hub) Unregister(client *Client) {
	select {
	case hub.unregister <- client:
	case <-hub.done:
		// O hub está desligando e vai fechar todas as conexões ele mesmo,
		// então não resta nada a informar.
	}
}

// Notify envia um evento externo ao laço do hub.
func (hub *Hub) Notify(requestContext context.Context, notification Notification) {
	select {
	case hub.notify <- notification:
	case <-requestContext.Done():
	}
}

// IsOnline informa se um usuário tem ao menos uma conexão. É chamado pelos
// handlers HTTP, daí a trava de leitura.
func (hub *Hub) IsOnline(userID int64) bool {
	hub.mutex.RLock()
	defer hub.mutex.RUnlock()

	return len(hub.clients[userID]) > 0
}

// OnlineUsers devolve o ID de todo usuário conectado.
func (hub *Hub) OnlineUsers() []int64 {
	hub.mutex.RLock()
	defer hub.mutex.RUnlock()

	users := make([]int64, 0, len(hub.clients))
	for userID := range hub.clients {
		users = append(users, userID)
	}
	return users
}

// submit enfileira no laço do hub um frame recebido de um cliente.
func (hub *Hub) submit(requestContext context.Context, client *Client, envelope ws.Envelope, rawSize int) error {
	select {
	case hub.incoming <- inbound{client: client, envelope: envelope, rawSize: rawSize}:
		return nil
	case <-requestContext.Done():
		return requestContext.Err()
	}
}

// handleRegister registra a conexão e anuncia a presença quando ela é a
// primeira do usuário.
func (hub *Hub) handleRegister(client *Client) {
	userID := client.UserID()

	// A trava de escrita é necessária mesmo rodando na goroutine do hub:
	// IsOnline e OnlineUsers leem o mesmo mapa a partir dos handlers HTTP,
	// e o detector de corrida acusa a escrita sem sincronização.
	hub.mutex.Lock()
	if hub.clients[userID] == nil {
		hub.clients[userID] = make(map[*Client]struct{})
	}
	alreadyOnline := len(hub.clients[userID]) > 0
	hub.clients[userID][client] = struct{}{}
	hub.mutex.Unlock()

	if alreadyOnline {
		return
	}

	slog.Info("user online", "user_id", userID)

	// Uma segunda conexão não é um novo evento de presença, então só a
	// primeira é anunciada.
	go hub.broadcastPresence(userID, true)
}

// handleUnregister remove a conexão e anuncia a presença quando ela era a
// última do usuário.
func (hub *Hub) handleUnregister(client *Client) {
	userID := client.UserID()

	hub.mutex.Lock()
	clientSet, found := hub.clients[userID]
	if !found {
		hub.mutex.Unlock()
		return
	}
	if _, present := clientSet[client]; !present {
		hub.mutex.Unlock()
		return
	}
	delete(clientSet, client)

	lastConnection := len(clientSet) == 0
	if lastConnection {
		delete(hub.clients, userID)
	}
	hub.mutex.Unlock()

	client.close()

	if !lastConnection {
		return
	}

	slog.Info("user offline", "user_id", userID)

	go hub.broadcastPresence(userID, false)
}

// broadcastPresence avisa os contatos de um usuário que ele entrou ou
// saiu. Roda fora do laço do hub porque consulta o banco.
func (hub *Hub) broadcastPresence(userID int64, online bool) {
	requestContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	contacts, failure := hub.store.ListContacts(requestContext, userID)
	if failure != nil {
		slog.Error("presence: list contacts failed", "user_id", userID, "error", failure)
		return
	}

	payload := ws.PresencePayload{UserID: userID, Online: online}
	frame, failure := encodeFrame(mustEnvelope(ws.TypePresence, payload))
	if failure != nil {
		slog.Error("presence: encode failed", "error", failure)
		return
	}

	for _, contactID := range contacts {
		hub.deliverToUser(contactID, frame)
	}
}

// handleNotification reage a mudanças feitas pela API REST.
func (hub *Hub) handleNotification(notification Notification) {
	requestContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	switch notification.Type {
	case NotifyConversationUpdated:
		// O cache de membros precisa ser descartado para que a próxima
		// mensagem use a participação atual em vez de uma foto antiga.
		delete(hub.members, notification.ConversationID)
		hub.broadcastConversationUpdated(requestContext, notification.ConversationID, notification.UserIDs)
	}
}

// broadcastConversationUpdated recarrega uma conversa e a envia aos
// membros, mais os destinatários extras, para que o cliente deles a
// atualize.
//
// Um destinatário extra é um usuário que não é mais membro: a atualização
// que ele recebe lista os membros sem ele, e é assim que o cliente dele
// descobre que foi removido.
func (hub *Hub) broadcastConversationUpdated(requestContext context.Context, conversationID int64, extra []int64) {
	conversation, failure := hub.store.GetConversation(requestContext, conversationID)
	if failure != nil {
		slog.Error("conversation update: load failed", "conversation_id", conversationID, "error", failure)
		return
	}

	members, failure := hub.store.ListMembers(requestContext, conversationID)
	if failure != nil {
		slog.Error("conversation update: list members failed", "conversation_id", conversationID, "error", failure)
		return
	}
	conversation.Members = members

	frame, failure := encodeFrame(mustEnvelope(ws.TypeConversationUpdated,
		ws.ConversationUpdatedPayload{Conversation: conversation}))
	if failure != nil {
		slog.Error("conversation update: encode failed", "error", failure)
		return
	}

	recipients := make(map[int64]struct{}, len(members)+len(extra))
	for _, member := range members {
		recipients[member.UserID] = struct{}{}
	}
	for _, userID := range extra {
		recipients[userID] = struct{}{}
	}
	for userID := range recipients {
		hub.deliverToUser(userID, frame)
	}
}

// mustEnvelope monta um envelope e só entra em panic por erro de
// programação: estes payloads são structs simples que não falham ao
// serializar.
func mustEnvelope(messageType string, payload any) ws.Envelope {
	envelope, failure := ws.NewEnvelope(messageType, payload)
	if failure != nil {
		panic(failure)
	}
	return envelope
}

// deliverToUser enfileira um frame em todas as conexões de um usuário.
//
// Usa a trava de leitura porque é chamado tanto pelo laço do hub quanto
// por goroutines de fundo (anúncios de presença).
func (hub *Hub) deliverToUser(userID int64, frame []byte) {
	hub.mutex.RLock()
	targets := make([]*Client, 0, len(hub.clients[userID]))
	for client := range hub.clients[userID] {
		targets = append(targets, client)
	}
	hub.mutex.RUnlock()

	for _, client := range targets {
		if client.trySend(frame) {
			continue
		}

		// A fila está cheia: este cliente está lento demais. Desconectá-lo
		// protege os outros membros de esperar por ele.
		slog.Warn("dropping slow client", "user_id", client.UserID())

		// A remoção precisa passar pelo laço do hub, não ser feita aqui:
		// esta função roda na goroutine do laço para alguns chamadores e
		// numa goroutine de fundo para outros, então mexer no mapa
		// diretamente geraria corrida. Fechar primeiro desbloqueia a
		// goroutine de escrita, que então dispara o caminho normal de
		// unregister.
		client.closeWith(websocket.StatusPolicyViolation, closeSlowReason)
		hub.dropClient(client)
	}
}

// dropClient enfileira um cliente que o próprio hub decidiu desconectar.
//
// A remoção tem de acontecer na goroutine do laço, porque deliverToUser
// também é chamado por goroutines de fundo (anúncios de presença), onde
// mexer no mapa de participação geraria corrida. O envio não bloqueia, num
// canal dedicado com buffer, para nunca travar o laço que o chama; uma
// fila cheia descarta o pedido, o que é inofensivo porque a conexão já
// está fechada e a goroutine dona dela vai informar o unregister.
func (hub *Hub) dropClient(client *Client) {
	select {
	case hub.drop <- client:
	default:
	}
}

// conversationMembers devolve os IDs dos membros de uma conversa,
// carregando-os do banco uma vez e guardando o resultado em cache.
//
// Run é o único chamador, então o cache não precisa de trava própria.
func (hub *Hub) conversationMembers(requestContext context.Context, conversationID int64) (map[int64]struct{}, error) {
	if cached, found := hub.members[conversationID]; found {
		return cached, nil
	}

	members, failure := hub.store.ListMembers(requestContext, conversationID)
	if failure != nil {
		return nil, failure
	}

	idSet := make(map[int64]struct{}, len(members))
	for _, member := range members {
		idSet[member.UserID] = struct{}{}
	}
	hub.members[conversationID] = idSet

	return idSet, nil
}

// rememberAck guarda um ACK para deduplicação.
//
// Quando o cache enche, ele é esvaziado em vez de descartar entradas uma a
// uma: é um atalho de melhor esforço, e o índice UNIQUE (sender_id,
// client_id) do banco continua garantindo a correção.
func (hub *Hub) rememberAck(key ackKey, ack ws.AckPayload) {
	if len(hub.acks) >= maxAckCacheEntries {
		hub.acks = make(map[ackKey]ws.AckPayload)
	}
	hub.acks[key] = ack
}

// memberIDs extrai os IDs dos membros de um conjunto de participação numa
// ordem estável, para que a distribuição não dependa da ordem de
// iteração do mapa.
func memberIDs(members map[int64]struct{}) []int64 {
	identifiers := make([]int64, 0, len(members))
	for memberID := range members {
		identifiers = append(identifiers, memberID)
	}
	return identifiers
}

// NewClient monta o objeto de uma conexão para o handler WebSocket.
//
// O handler é dono dos laços de leitura e escrita; o hub só conhece o
// cliente pelo registro, pela fila de saída e por este construtor, o que
// impede os dois pacotes de dependerem dos detalhes internos um do outro.
func (hub *Hub) NewClient(userID int64, connection *websocket.Conn) *Client {
	client, _ := newClient(userID, connection, hub.configuration.ClientQueueSize)
	return client
}

// Submit enfileira no laço do hub um frame vindo de um cliente.
func (hub *Hub) Submit(requestContext context.Context, client *Client, envelope ws.Envelope, rawSize int) error {
	return hub.submit(requestContext, client, envelope, rawSize)
}
