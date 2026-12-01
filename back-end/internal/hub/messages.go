package hub

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/db"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/ws"
)

// handleIncoming despacha um frame de um cliente.
//
// Roda na goroutine do hub, então não pode bloquear: as únicas operações
// permitidas aqui são buscas em mapa, atribuição de sequence e envios por
// canal. Tudo o que envolve banco ou rede acontece em outra goroutine.
func (hub *Hub) handleIncoming(requestContext context.Context, incoming inbound) {
	switch incoming.envelope.Type {
	case ws.TypeMessageSend:
		hub.handleMessageSend(requestContext, incoming)
	case ws.TypeMessageDelivered:
		hub.handleReceipt(requestContext, incoming, models.StatusDelivered)
	case ws.TypeMessageRead:
		hub.handleReceipt(requestContext, incoming, models.StatusRead)
	case ws.TypeSync:
		hub.handleSync(requestContext, incoming)
	default:
		hub.sendError(incoming.client, "unknown_type", "unsupported message type", "")
	}
}

// handleMessageSend valida, atribui uma sequence, confirma e distribui a
// mensagem aos membros da conversa.
func (hub *Hub) handleMessageSend(requestContext context.Context, incoming inbound) {
	var payload ws.SendPayload
	if failure := json.Unmarshal(incoming.envelope.Data, &payload); failure != nil {
		hub.sendError(incoming.client, "invalid_payload", "malformed message payload", "")
		return
	}

	senderID := incoming.client.UserID()
	payload.ClientID = strings.TrimSpace(payload.ClientID)
	payload.Body = strings.TrimSpace(payload.Body)

	if payload.ClientID == "" {
		hub.sendError(incoming.client, "missing_client_id", "client_id is required", "")
		return
	}
	if payload.ConversationID <= 0 {
		hub.sendError(incoming.client, "invalid_conversation_id", "conversation_id is required", payload.ClientID)
		return
	}
	if payload.Body == "" {
		hub.sendError(incoming.client, "empty_body", "message body must not be empty", payload.ClientID)
		return
	}
	if len([]rune(payload.Body)) > hub.configuration.MessageLimitChars {
		hub.sendError(incoming.client, "body_too_long",
			"message body exceeds the maximum length", payload.ClientID)
		return
	}

	// Deduplicação: um cliente que não recebeu o ACK reenvia o mesmo
	// client_id e precisa receber a mesma resposta em vez de uma segunda
	// cópia da mensagem.
	key := ackKey{senderID: senderID, clientID: payload.ClientID}
	if previous, found := hub.acks[key]; found {
		frame, failure := encodeFrame(mustEnvelope(ws.TypeMessageAck, previous))
		if failure == nil {
			incoming.client.trySend(frame)
		}
		return
	}

	members, failure := hub.conversationMembers(requestContext, payload.ConversationID)
	if failure != nil {
		hub.sendError(incoming.client, "conversation_not_found", "conversation not found", payload.ClientID)
		return
	}

	if _, isMember := members[senderID]; !isMember {
		// Responder como se a conversa não existisse evita revelar a
		// existência dela a alguém de fora.
		hub.sendError(incoming.client, "not_a_member", "you are not a member of this conversation", payload.ClientID)
		return
	}

	// Run é o único escritor, então incrementar o contador aqui não gera
	// corrida. Na primeira mensagem de uma conversa o valor é inicializado
	// a partir do banco.
	sequence, failure := hub.nextSequence(requestContext, payload.ConversationID)
	if failure != nil {
		hub.sendError(incoming.client, "internal_error", "could not assign a sequence", payload.ClientID)
		return
	}

	now := time.Now().UTC()
	message := models.Message{
		ConversationID: payload.ConversationID,
		Sequence:       sequence,
		SenderID:       senderID,
		ClientID:       payload.ClientID,
		Body:           payload.Body,
		CreatedAt:      now,
	}

	ack := ws.AckPayload{
		ClientID:       payload.ClientID,
		Sequence:       sequence,
		ConversationID: payload.ConversationID,
		CreatedAt:      now.Format(time.RFC3339Nano),
	}

	// O ID real da mensagem é atribuído pelo banco, então a mensagem vai
	// para o pool de persistência e uma goroutine espera a linha gravada.
	// Até o pool responder, a mensagem fica em unsaved para que um sync
	// que chegue nessa janela ainda a encontre.
	var result <-chan models.Message
	if hub.persister != nil {
		var failure error
		result, failure = hub.persister.Enqueue(requestContext, message)
		if failure != nil {
			// A mensagem não foi aceita, então nada dela pode sobrar: um
			// ACK em cache responderia à nova tentativa do cliente como se
			// ela tivesse sido gravada, e uma sequence consumida deixaria
			// um buraco permanente que os clientes que preenchem lacunas
			// nunca veriam fechado. Run é o único escritor e nada rodou
			// desde nextSequence, então devolver o número é seguro.
			slog.Error("enqueue failed", "conversation_id", message.ConversationID, "error", failure)
			hub.sequences[payload.ConversationID] = sequence - 1
			hub.sendError(incoming.client, "internal_error", "could not persist the message", payload.ClientID)
			return
		}
		hub.rememberUnsaved(message)
	}

	// Só agora a mensagem foi realmente aceita: um reenvio do mesmo
	// client_id recebe esta resposta em vez de uma segunda cópia.
	hub.rememberAck(key, ack)

	// Entrega a todos os membros, incluindo as outras conexões do
	// remetente, para que uma segunda janela do mesmo usuário fique em dia.
	newFrame, failure := encodeFrame(mustEnvelope(ws.TypeMessageNew, message))
	if failure != nil {
		slog.Error("encode message.new failed", "error", failure)
		return
	}
	for userID := range members {
		hub.deliverToUser(userID, newFrame)
	}

	if result == nil {
		// Sem persistência (testes): responde na hora, sem ID.
		hub.sendAck(incoming.client, ack)
		return
	}

	// Uma goroutine por mensagem cuida do ACK, então o laço do hub nunca
	// espera o disco. Ela não pode mexer no estado do hub; tudo o que
	// descobre volta ao laço por hub.persisted.
	go hub.awaitPersisted(incoming.client, key, ack, message, result)
}

// awaitPersisted envia o ACK quando o pool grava a mensagem, ou depois de
// ackWaitTimeout sem ID, e então informa o resultado ao laço.
//
// Sempre espera a resposta do pool, mesmo depois de um ACK enviado por
// timeout, porque o laço precisa saber quando a mensagem saiu da fila para
// tirá-la de unsaved. O pool responde por toda mensagem, também em caso de
// falha e durante o desligamento, então a espera termina.
func (hub *Hub) awaitPersisted(client *Client, key ackKey, ack ws.AckPayload, message models.Message, result <-chan models.Message) {
	timer := time.NewTimer(ackWaitTimeout)
	defer timer.Stop()

	var row models.Message
	acked := false

	select {
	case row = <-result:
	case <-timer.C:
		slog.Warn("ack sent before the message was stored",
			"conversation_id", message.ConversationID, "client_id", key.clientID)
		hub.sendAck(client, ack)
		acked = true
		row = <-result
	}

	final := ack
	stored := row.ID != 0
	if stored {
		final.ID = row.ID
		final.CreatedAt = row.CreatedAt.Format(time.RFC3339Nano)
	}

	if !acked {
		hub.sendAck(client, final)
	}

	select {
	case hub.persisted <- persistedMessage{
		key:            key,
		ack:            final,
		stored:         stored,
		conversationID: message.ConversationID,
		sequence:       message.Sequence,
	}:
	case <-hub.done:
		// O hub parou; não resta estado a atualizar.
	}
}

// sendAck enfileira um frame message.ack para uma conexão.
func (hub *Hub) sendAck(client *Client, ack ws.AckPayload) {
	frame, failure := encodeFrame(mustEnvelope(ws.TypeMessageAck, ack))
	if failure != nil {
		slog.Error("encode message.ack failed", "error", failure)
		return
	}
	client.trySend(frame)
}

// rememberUnsaved registra uma mensagem que o banco ainda não confirmou.
// Run é o único chamador.
func (hub *Hub) rememberUnsaved(message models.Message) {
	byConversation := hub.unsaved[message.ConversationID]
	if byConversation == nil {
		byConversation = make(map[int64]models.Message)
		hub.unsaved[message.ConversationID] = byConversation
	}
	byConversation[message.Sequence] = message
}

// handlePersisted roda no laço quando o pool respondeu por uma mensagem: a
// mensagem sai de unsaved, e o cache de deduplicação aprende o ID do banco
// quando houver um.
func (hub *Hub) handlePersisted(persisted persistedMessage) {
	if byConversation := hub.unsaved[persisted.conversationID]; byConversation != nil {
		delete(byConversation, persisted.sequence)
		if len(byConversation) == 0 {
			delete(hub.unsaved, persisted.conversationID)
		}
	}

	if persisted.stored {
		hub.rememberAck(persisted.key, persisted.ack)
	}
}

// ackWaitTimeout limita quanto tempo o ACK espera pelo ID atribuído pelo
// banco.
//
// O pool de persistência despacha a cada 200ms, então isto cobre com folga
// uma gravação normal e ainda garante uma resposta se o banco estiver
// lento ou indisponível: a mensagem é entregue de qualquer forma, e o
// cliente descobre o ID pelo message.new.
const ackWaitTimeout = 2 * time.Second

// nextSequence devolve o próximo número de sequence de uma conversa,
// inicializando o contador em memória a partir do banco no primeiro uso.
func (hub *Hub) nextSequence(requestContext context.Context, conversationID int64) (int64, error) {
	current, found := hub.sequences[conversationID]
	if !found {
		if hub.store == nil {
			current = 0
		} else {
			stored, failure := hub.store.LastSequence(requestContext, conversationID)
			if failure != nil {
				return 0, failure
			}
			current = stored
		}
	}

	next := current + 1
	hub.sequences[conversationID] = next

	return next, nil
}

// handleReceipt processa uma confirmação de entrega ou de leitura.
//
// O status vai para os outros membros na hora. A gravação da marca é
// entregue ao gravador de confirmações, que a junta em lote com as outras
// confirmações dos milissegundos seguintes.
func (hub *Hub) handleReceipt(requestContext context.Context, incoming inbound, status string) {
	var payload ws.ReadReceiptPayload
	if failure := json.Unmarshal(incoming.envelope.Data, &payload); failure != nil {
		hub.sendError(incoming.client, "invalid_payload", "malformed receipt payload", "")
		return
	}
	if payload.UpToSequence <= 0 {
		hub.sendError(incoming.client, "invalid_sequence", "up_to_sequence must be a positive integer", "")
		return
	}

	userID := incoming.client.UserID()

	members, failure := hub.conversationMembers(requestContext, payload.ConversationID)
	if failure != nil {
		hub.sendError(incoming.client, "conversation_not_found", "conversation not found", "")
		return
	}
	if _, isMember := members[userID]; !isMember {
		hub.sendError(incoming.client, "not_a_member", "you are not a member of this conversation", "")
		return
	}

	hub.queueReceipt(payload.ConversationID, userID, payload.UpToSequence, status)

	statusFrame, failure := encodeFrame(mustEnvelope(ws.TypeMessageStatus, ws.StatusPayload{
		ConversationID: payload.ConversationID,
		UserID:         userID,
		UpToSequence:   payload.UpToSequence,
		Status:         status,
	}))
	if failure != nil {
		slog.Error("encode message.status failed", "error", failure)
		return
	}

	for memberID := range members {
		if memberID == userID {
			continue
		}
		hub.deliverToUser(memberID, statusFrame)
	}
}

// queueReceipt entrega uma confirmação ao gravador de confirmações sem
// bloquear o laço.
//
// Quando a fila está cheia, a gravação é pulada e registrada no log. Nada
// se perde de vez: as marcas são cumulativas, então a próxima confirmação
// do membro carrega esta junto.
func (hub *Hub) queueReceipt(conversationID, userID, upTo int64, status string) {
	if hub.store == nil {
		return
	}

	receipt := db.Receipt{ConversationID: conversationID, UserID: userID}
	if status == models.StatusRead {
		receipt.Read = upTo
	} else {
		receipt.Delivered = upTo
	}

	select {
	case hub.receipts <- receipt:
	default:
		slog.Warn("receipt queue full, skipping write",
			"conversation_id", conversationID, "user_id", userID, "status", status)
	}
}

// runReceiptWriter junta as confirmações numa entrada por (conversa,
// membro), mantendo as maiores sequences de entrega e de leitura, e as
// grava numa transação a cada receiptFlushEvery ou quando há
// maxReceiptBatch membros pendentes. Retorna depois que a fila é fechada e
// despachada.
func (hub *Hub) runReceiptWriter() {
	defer hub.waitGroup.Done()

	type memberKey struct{ conversationID, userID int64 }
	pending := make(map[memberKey]db.Receipt)

	flush := func() {
		if len(pending) == 0 {
			return
		}

		batch := make([]db.Receipt, 0, len(pending))
		for _, receipt := range pending {
			batch = append(batch, receipt)
		}
		clear(pending)

		requestContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if failure := hub.store.ApplyReceipts(requestContext, batch); failure != nil {
			slog.Error("persist receipts failed", "count", len(batch), "error", failure)
		}
	}

	ticker := time.NewTicker(receiptFlushEvery)
	defer ticker.Stop()

	for {
		select {
		case receipt, found := <-hub.receipts:
			if !found {
				flush()
				return
			}

			key := memberKey{receipt.ConversationID, receipt.UserID}
			current := pending[key]
			current.ConversationID, current.UserID = receipt.ConversationID, receipt.UserID
			current.Delivered = max(current.Delivered, receipt.Delivered)
			current.Read = max(current.Read, receipt.Read)
			pending[key] = current

			if len(pending) >= maxReceiptBatch {
				flush()
			}

		case <-ticker.C:
			flush()
		}
	}
}

// maxSyncMessagesPerConversation limita o preenchimento offline. Um
// cliente que ficou fora tempo suficiente para passar disso usa a
// paginação REST, o que impede um frame de carregar um payload sem limite.
const maxSyncMessagesPerConversation = 500

// handleSync envia as mensagens que um cliente reconectando perdeu.
func (hub *Hub) handleSync(requestContext context.Context, incoming inbound) {
	var payload ws.SyncPayload
	if failure := json.Unmarshal(incoming.envelope.Data, &payload); failure != nil {
		hub.sendError(incoming.client, "invalid_payload", "malformed sync payload", "")
		return
	}

	userID := incoming.client.UserID()
	client := incoming.client

	// Tira uma foto das mensagens que o banco ainda não confirmou. Ela é
	// tirada aqui, no laço, antes da consulta abaixo: uma mensagem gravada
	// depois da foto está nela, e uma gravada antes está no banco, então a
	// combinação não perde nenhuma. Mensagens aceitas depois da foto chegam
	// a esta conexão ao vivo, já que ela está registrada.
	unsaved := make(map[int64][]models.Message, len(hub.unsaved))
	for conversationID, byConversation := range hub.unsaved {
		for _, message := range byConversation {
			unsaved[conversationID] = append(unsaved[conversationID], message)
		}
	}

	// Montar o preenchimento lê o banco, então roda fora do laço do hub; os
	// frames são enfileirados pelo mesmo canal com buffer.
	go func() {
		syncContext, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		if hub.store == nil {
			return
		}

		// Parte do que o cliente informou e depois cobre também as
		// conversas que ele não mencionou (um grupo criado enquanto estava
		// offline, por exemplo).
		known := make(map[int64]int64, len(payload.Conversations))
		for _, conversationSequence := range payload.Conversations {
			known[conversationSequence.ConversationID] = conversationSequence.LastSequence
		}

		conversations, failure := hub.store.ListUserConversations(syncContext, userID)
		if failure != nil {
			slog.Error("sync: list conversations failed", "user_id", userID, "error", failure)
			return
		}

		for _, conversation := range conversations {
			from := known[conversation.ID]

			stored, failure := hub.store.ListMessagesAfter(syncContext, conversation.ID, from, maxSyncMessagesPerConversation)
			if failure != nil {
				slog.Error("sync: list messages failed", "conversation_id", conversation.ID, "error", failure)
				continue
			}

			messages := mergeBackfill(stored, unsaved[conversation.ID], from, maxSyncMessagesPerConversation)

			for _, message := range messages {
				frame, failure := encodeFrame(mustEnvelope(ws.TypeMessageNew, message))
				if failure != nil {
					continue
				}
				if !client.trySend(frame) {
					// A fila encheu: o cliente está lento demais para
					// receber o preenchimento inteiro. Para de enviar, mas
					// segue adiante para que o sync.end ainda seja enviado
					// abaixo — sem ele o cliente esperaria para sempre,
					// sem saber que o preenchimento terminou.
					slog.Warn("sync: client queue full, truncating backfill",
						"user_id", userID, "conversation_id", conversation.ID)
					break
				}
			}
		}

		endFrame, failure := encodeFrame(ws.Envelope{Type: ws.TypeSyncEnd})
		if failure != nil {
			slog.Error("sync: encode sync.end failed", "error", failure)
			return
		}
		if !client.trySend(endFrame) {
			slog.Warn("sync: could not queue sync.end", "user_id", userID)
		}
	}()
}

// mergeBackfill combina as mensagens gravadas depois de uma sequence com
// as não confirmadas, descartando duplicatas (uma mensagem pode estar nas
// duas quando foi gravada entre a foto e a consulta), em ordem crescente
// de sequence e limitado a limit.
func mergeBackfill(stored, unsaved []models.Message, after int64, limit int) []models.Message {
	if len(unsaved) == 0 {
		return stored
	}

	bySequence := make(map[int64]models.Message, len(stored)+len(unsaved))
	for _, message := range unsaved {
		if message.Sequence > after {
			bySequence[message.Sequence] = message
		}
	}
	// As linhas gravadas prevalecem: elas trazem o ID do banco.
	for _, message := range stored {
		bySequence[message.Sequence] = message
	}

	merged := make([]models.Message, 0, len(bySequence))
	for _, message := range bySequence {
		merged = append(merged, message)
	}
	sort.Slice(merged, func(left, right int) bool { return merged[left].Sequence < merged[right].Sequence })

	if len(merged) > limit {
		merged = merged[:limit]
	}
	return merged
}

// sendError informa uma requisição rejeitada ao cliente que a fez.
func (hub *Hub) sendError(client *Client, code, message, clientID string) {
	frame, failure := encodeFrame(mustEnvelope(ws.TypeError, ws.ErrorPayload{
		Code:     code,
		Message:  message,
		ClientID: clientID,
	}))
	if failure != nil {
		slog.Error("encode error frame failed", "error", failure)
		return
	}
	client.trySend(frame)
}
