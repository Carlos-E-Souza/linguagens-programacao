package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/wailsapp/wails/v2/pkg/runtime"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/cache"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/events"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/queue"
	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/wsclient"
)

// defaultServerURL é usado quando SERVER_URL não está definida.
const defaultServerURL = "http://localhost:8080"

// pageSize é o tamanho de cada página do histórico.
const pageSize = 50

// maxMessageChars é o tamanho máximo de uma mensagem, o mesmo limite do servidor (MESSAGE_LIMIT_CHARS).
const maxMessageChars = 4000

// App é a estrutura exposta para a interface pelo Wails. Seus métodos públicos viram funções em
// wailsjs/go/main/App.js; os erros devolvidos chegam à interface como promessas rejeitadas com texto amigável.
type App struct {
	wailsContext context.Context
	serverURL    string
	wsURL        string
	apiClient    *api.Client
	emit         events.Emitter

	mutex   sync.Mutex
	session *session
}

// session agrupa o que existe apenas enquanto há um usuário logado. Goroutines em segundo plano guardam o ponteiro
// da sessão em que nasceram e descartam o resultado se ela já tiver terminado.
type session struct {
	user           api.User
	cache          *cache.Cache
	wsClient       *wsclient.Client
	queue          *queue.Queue
	sessionContext context.Context
	cancel         context.CancelFunc
	wsDone         chan struct{}
	ended          bool

	// A conexão WebSocket e consume usam estes campos ao sincronizar após reconectar.
	syncMutex      sync.Mutex
	syncGeneration uint64
	syncActive     bool
	syncFrom       map[int64]int64
	syncMessages   []api.Message

	refreshMutex        sync.Mutex
	refreshRetryPending bool

	// fillGap usa estes campos para não buscar o mesmo buraco duas vezes ao mesmo tempo.
	gapMutex   sync.Mutex
	gapFilling map[int64]bool
}

// NewApp cria a aplicação lendo SERVER_URL do ambiente.
func NewApp() *App {
	serverURL := strings.TrimRight(os.Getenv("SERVER_URL"), "/")
	if serverURL == "" {
		serverURL = defaultServerURL
	}
	wsURL, failure := wsclient.URLFromServer(serverURL)
	if failure != nil {
		log.Printf("SERVER_URL inválida (%v); usando %s", failure, defaultServerURL)
		serverURL = defaultServerURL
		wsURL, _ = wsclient.URLFromServer(serverURL)
	}
	app := &App{serverURL: serverURL, wsURL: wsURL, apiClient: api.NewClient(serverURL)}
	app.apiClient.OnUnauthorized = func() { go app.expireSession(nil) }
	app.emit = func(string, ...any) {}
	return app
}

// startup é chamado pelo Wails ao iniciar; guarda o contexto usado pelo runtime.
func (app *App) startup(requestContext context.Context) {
	app.wailsContext = requestContext
	app.emit = func(name string, data ...any) { runtime.EventsEmit(requestContext, name, data...) }
}

// shutdown é chamado pelo Wails ao fechar a janela: encerra a conexão e fecha o cache, mantendo a sessão salva.
func (app *App) shutdown(context.Context) {
	app.mutex.Lock()
	userSession := app.session
	app.session = nil
	app.mutex.Unlock()
	if userSession != nil {
		app.endSession(userSession)
	}
}

// Register cadastra um novo usuário. Não faz login; a interface chama Login em seguida.
func (app *App) Register(username, displayName, password string) (api.User, error) {
	user, failure := app.apiClient.Register(app.context(), strings.TrimSpace(username), strings.TrimSpace(displayName), password)
	if failure != nil {
		return api.User{}, friendly(failure, map[int]string{
			http.StatusConflict:   "Esse nome de usuário já está em uso. Escolha outro.",
			http.StatusBadRequest: "Confira o nome de usuário, o nome de exibição (até 64 caracteres) e a senha (de 8 a 72 caracteres).",
		})
	}
	return user, nil
}

// Login autentica, abre o cache local do usuário, salva a sessão e conecta o WebSocket.
func (app *App) Login(username, password string) (api.User, error) {
	response, failure := app.apiClient.Login(app.context(), strings.TrimSpace(username), password)
	if failure != nil {
		return api.User{}, friendly(failure, map[int]string{
			http.StatusUnauthorized: "Usuário ou senha incorretos.",
		})
	}
	if failure := app.startSession(response.Token, response.User, true); failure != nil {
		log.Printf("iniciar sessão: %v", failure)
		return api.User{}, errors.New("Não foi possível abrir os dados locais do aplicativo.")
	}
	return response.User, nil
}

// RestoreSession usa o token salvo do último usuário. Devolve nil se não houver sessão válida. Funciona sem rede:
// o token só é descartado se estiver vencido ou se o servidor recusá-lo depois.
func (app *App) RestoreSession() (*api.User, error) {
	if userSession := app.current(); userSession != nil {
		user := userSession.user
		return &user, nil
	}
	directory, failure := cache.Directory()
	if failure != nil {
		return nil, nil
	}
	username, failure := cache.LoadLastUser(directory)
	if failure != nil || username == "" {
		return nil, nil
	}
	localCache, failure := cache.Open(cache.PathFor(directory, username))
	if failure != nil {
		log.Printf("restaurar sessão: %v", failure)
		return nil, nil
	}
	token, user, found, failure := localCache.LoadSession(app.context())
	localCache.Close()
	if failure != nil || !found {
		return nil, nil
	}
	if tokenExpired(token, time.Now()) {
		app.forgetSession(username)
		return nil, nil
	}
	if failure := app.startSession(token, user, false); failure != nil {
		log.Printf("restaurar sessão: %v", failure)
		return nil, nil
	}
	return &user, nil
}

// Logout desconecta, apaga o token salvo e fecha o cache.
func (app *App) Logout() {
	app.mutex.Lock()
	userSession := app.session
	app.session = nil
	app.mutex.Unlock()
	if userSession == nil {
		return
	}
	app.endSession(userSession)
	app.forgetSession(userSession.user.Username)
}

// CurrentUser devolve o usuário logado, ou nil.
func (app *App) CurrentUser() *api.User {
	userSession := app.current()
	if userSession == nil {
		return nil
	}
	user := userSession.user
	return &user
}

// ConnectionState devolve connected, connecting ou disconnected.
func (app *App) ConnectionState() string {
	userSession := app.current()
	if userSession == nil {
		return events.StateDisconnected
	}
	return userSession.wsClient.State()
}

// ListConversations devolve as conversas do cache na hora e atualiza do servidor em segundo plano, emitindo
// conversation:updated para cada conversa que mudou e conversation:removed para as que sumiram.
func (app *App) ListConversations() ([]api.Conversation, error) {
	userSession := app.current()
	if userSession == nil {
		return nil, errNoSession
	}
	conversations, failure := userSession.cache.ListConversations(userSession.sessionContext)
	if failure != nil {
		log.Printf("listar conversas do cache: %v", failure)
		return nil, errors.New("Não foi possível ler as conversas salvas.")
	}
	go app.refreshConversations(userSession, conversations)
	return nonNil(conversations), nil
}

func (app *App) refreshConversations(userSession *session, cached []api.Conversation) {
	_, removed, failure := app.fetchConversations(userSession)
	if failure != nil {
		if errors.Is(failure, errStaleConversations) && app.isCurrent(userSession) {
			userSession.refreshMutex.Lock()
			if userSession.refreshRetryPending {
				userSession.refreshMutex.Unlock()
				return
			}
			userSession.refreshRetryPending = true
			userSession.refreshMutex.Unlock()
			go func() {
				clearPending := func() {
					userSession.refreshMutex.Lock()
					userSession.refreshRetryPending = false
					userSession.refreshMutex.Unlock()
				}
				timer := time.NewTimer(200 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-userSession.sessionContext.Done():
					clearPending()
					return
				case <-timer.C:
					clearPending()
					if app.isCurrent(userSession) {
						cached, failure := userSession.cache.ListConversations(userSession.sessionContext)
						if failure == nil {
							app.refreshConversations(userSession, cached)
						}
					}
				}
			}()
			return
		}
		if !errors.Is(failure, api.ErrNetwork) && userSession.sessionContext.Err() == nil {
			log.Printf("atualizar conversas: %v", failure)
		}
		return
	}
	saved, failure := userSession.cache.ListConversations(userSession.sessionContext)
	if failure != nil || !app.isCurrent(userSession) {
		return
	}
	before := make(map[int64]string, len(cached))
	for _, conversation := range cached {
		before[conversation.ID] = fingerprint(conversation)
	}
	for _, conversation := range saved {
		if before[conversation.ID] != fingerprint(conversation) {
			// Outro evento pode ter mudado esta conversa depois da lista acima.
			app.emitConversation(userSession, conversation.ID)
		}
	}
	for _, conversationID := range removed {
		if _, exists, failure := userSession.cache.GetConversation(userSession.sessionContext, conversationID); failure == nil && !exists && app.isCurrent(userSession) {
			app.emit(events.ConversationRemoved, events.ConversationRemovedPayload{ConversationID: conversationID})
		}
	}
}

var errStaleConversations = errors.New("a lista mudou durante a atualização")

// fetchConversations repete a busca se um evento alterou o cache enquanto o
// servidor preparava a resposta. Assim uma lista antiga não apaga uma conversa
// recém-criada nem regride presença, não lidas ou membros.
func (app *App) fetchConversations(userSession *session) ([]api.Conversation, []int64, error) {
	for attempt := 0; attempt < 3; attempt++ {
		revision := userSession.cache.Revision()
		fresh, failure := app.apiClient.ListConversations(userSession.sessionContext)
		if failure != nil {
			return nil, nil, failure
		}
		if failure := userSession.sessionContext.Err(); failure != nil {
			return nil, nil, failure
		}
		removed, applied, failure := userSession.cache.ReplaceConversationsIfCurrent(userSession.sessionContext, fresh, revision)
		if failure != nil {
			return nil, nil, failure
		}
		if applied {
			return fresh, removed, nil
		}
	}
	return nil, nil, errStaleConversations
}

// LoadMessages devolve uma página do histórico em ordem crescente, com sequência menor que before (0 = mais
// recentes). Usa o cache quando ele tem a página completa; senão busca no servidor e guarda. Sem rede, devolve o
// que houver no cache.
func (app *App) LoadMessages(conversationID, before int64) ([]api.Message, error) {
	userSession := app.current()
	if userSession == nil {
		return nil, errNoSession
	}
	cached, failure := userSession.cache.ListMessages(userSession.sessionContext, conversationID, before, pageSize)
	if failure != nil {
		log.Printf("ler mensagens do cache: %v", failure)
		return nil, errors.New("Não foi possível ler as mensagens salvas.")
	}

	upper := before
	if upper == 0 {
		conversation, found, failure := userSession.cache.GetConversation(userSession.sessionContext, conversationID)
		if failure == nil && found {
			upper = conversation.LastSequence + 1
		}
	}
	if upper > 0 && pageComplete(cached, upper, pageSize) {
		return nonNil(cached), nil
	}

	fresh, failure := app.apiClient.ListMessages(userSession.sessionContext, conversationID, before, pageSize)
	if failure != nil {
		if errors.Is(failure, api.ErrNetwork) {
			return nonNil(cached), nil
		}
		return nil, friendly(failure, map[int]string{
			http.StatusForbidden: "Você não participa mais desta conversa.",
			http.StatusNotFound:  "Esta conversa não existe mais.",
		})
	}
	if failure := userSession.cache.SaveMessages(userSession.sessionContext, fresh); failure != nil {
		log.Printf("salvar mensagens: %v", failure)
		return nonNil(fresh), nil
	}
	messages, failure := userSession.cache.ListMessages(userSession.sessionContext, conversationID, before, pageSize)
	if failure != nil {
		return nonNil(fresh), nil
	}
	return nonNil(messages), nil
}

// pageComplete informa se as mensagens do cache formam uma página sem buracos logo abaixo de upper: sequências
// consecutivas a partir de upper-1, com limit itens ou chegando à primeira mensagem da conversa.
func pageComplete(messages []api.Message, upper int64, limit int) bool {
	expected := upper - 1
	count := 0
	for index := len(messages) - 1; index >= 0; index-- {
		sequence := messages[index].Sequence
		if sequence == 0 {
			continue // pendente, ainda sem sequência
		}
		if sequence != expected {
			return false
		}
		expected--
		count++
	}
	return count >= limit || expected == 0
}

// startSession abre o cache, guarda a sessão (se fresh) e inicia a conexão WebSocket.
func (app *App) startSession(token string, user api.User, fresh bool) error {
	directory, failure := cache.Directory()
	if failure != nil {
		return failure
	}
	localCache, failure := cache.Open(cache.PathFor(directory, user.Username))
	if failure != nil {
		return failure
	}
	if fresh {
		if failure := localCache.SaveSession(app.context(), token, user); failure != nil {
			localCache.Close()
			return failure
		}
	}
	if failure := cache.SaveLastUser(directory, user.Username); failure != nil {
		log.Printf("salvar último usuário: %v", failure)
	}

	app.apiClient.SetToken(token)
	requestContext, cancel := context.WithCancel(app.context())
	userSession := &session{user: user, cache: localCache, sessionContext: requestContext, cancel: cancel, wsDone: make(chan struct{})}
	userSession.wsClient = wsclient.New(app.wsURL, app.apiClient.Token, wsclient.Options{})
	userSession.wsClient.OnState = func(state string) {
		if app.isCurrent(userSession) {
			app.emit(events.ConnectionState, state)
		}
	}
	userSession.queue = queue.New(localCache, func(message api.Message) error { return sendMessage(userSession.wsClient, message) }, queue.Options{})
	// Primeiro pede o histórico perdido; a fila pendente é reenviada após sync.end.
	userSession.wsClient.OnConnected = func() { app.startSync(userSession) }

	app.mutex.Lock()
	previousSession := app.session
	app.session = userSession
	app.mutex.Unlock()
	if previousSession != nil {
		app.endSession(previousSession)
	}

	go app.consume(userSession)
	go userSession.queue.Run(requestContext)
	go func() {
		failure := userSession.wsClient.Run(requestContext)
		close(userSession.wsDone)
		if errors.Is(failure, wsclient.ErrUnauthorized) {
			app.expireSession(userSession)
		}
	}()
	return nil
}

// SendMessage grava a mensagem como pendente, coloca na fila e envia se houver conexão. Devolve a mensagem na hora
// (status pending) para a interface exibir; o ACK chega depois pelo evento message:updated.
func (app *App) SendMessage(conversationID int64, body string) (api.Message, error) {
	userSession := app.current()
	if userSession == nil {
		return api.Message{}, errNoSession
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return api.Message{}, errors.New("Escreva uma mensagem antes de enviar.")
	}
	if length := len([]rune(body)); length > maxMessageChars {
		return api.Message{}, fmt.Errorf("A mensagem tem %d caracteres; o limite é %d.", length, maxMessageChars)
	}
	if _, found, failure := userSession.cache.GetConversation(userSession.sessionContext, conversationID); failure != nil || !found {
		return api.Message{}, errors.New("Esta conversa não está mais disponível.")
	}
	message := api.Message{
		ConversationID: conversationID,
		SenderID:       userSession.user.ID,
		ClientID:       uuid.NewString(),
		Body:           body,
		CreatedAt:      time.Now().UTC(),
		Status:         api.StatusPending,
	}
	if failure := userSession.queue.Add(userSession.sessionContext, message); failure != nil {
		log.Printf("enfileirar mensagem: %v", failure)
		return api.Message{}, errors.New("Não foi possível guardar a mensagem para envio.")
	}
	return message, nil
}

// RetryMessage coloca de novo na fila uma mensagem que falhou, com o mesmo client_id.
func (app *App) RetryMessage(clientID string) (api.Message, error) {
	userSession := app.current()
	if userSession == nil {
		return api.Message{}, errNoSession
	}
	message, found, failure := userSession.cache.GetMessage(userSession.sessionContext, clientID)
	if failure != nil || !found {
		return api.Message{}, errors.New("Esta mensagem não existe mais.")
	}
	if message.Status != api.StatusFailed {
		return message, nil
	}
	if failure := userSession.queue.Add(userSession.sessionContext, message); failure != nil {
		log.Printf("reenfileirar mensagem: %v", failure)
		return api.Message{}, errors.New("Não foi possível guardar a mensagem para envio.")
	}
	message.Status = api.StatusPending
	return message, nil
}

// sendMessage monta o envelope message.send e o entrega ao WebSocket.
func sendMessage(wsClient *wsclient.Client, message api.Message) error {
	envelope, failure := wsclient.NewEnvelope("message.send", map[string]any{
		"client_id":       message.ClientID,
		"conversation_id": message.ConversationID,
		"body":            message.Body,
	})
	if failure != nil {
		return failure
	}
	return wsClient.Send(envelope)
}

// consume trata os envelopes recebidos pelo WebSocket.
func (app *App) consume(userSession *session) {
	for {
		select {
		case envelope := <-userSession.wsClient.Received():
			switch envelope.Type {
			case "message.ack":
				app.handleAck(userSession, envelope.Data)
			case "message.new":
				app.handleMessageNew(userSession, envelope.Data)
			case "message.status":
				app.handleMessageStatus(userSession, envelope.Data)
			case "presence":
				app.handlePresence(userSession, envelope.Data)
			case "conversation.updated":
				app.handleConversationUpdated(userSession, envelope.Data)
			case "sync.end":
				app.finishSync(userSession)
			case "error":
				app.handleServerError(userSession, envelope.Data)
			}
		case <-userSession.sessionContext.Done():
			return
		}
	}
}

// handleAck tira a mensagem da fila, grava id, sequência e horário do servidor e avisa a interface.
func (app *App) handleAck(userSession *session, data json.RawMessage) {
	var ack struct {
		ClientID       string    `json:"client_id"`
		ID             int64     `json:"id"`
		ConversationID int64     `json:"conversation_id"`
		Sequence       int64     `json:"sequence"`
		CreatedAt      time.Time `json:"created_at"`
	}
	if failure := json.Unmarshal(data, &ack); failure != nil || ack.ClientID == "" {
		log.Printf("message.ack inválido: %s", data)
		return
	}
	if failure := userSession.queue.Ack(userSession.sessionContext, ack.ClientID); failure != nil {
		log.Printf("remover da fila: %v", failure)
	}
	message, found, failure := userSession.cache.AckMessage(userSession.sessionContext, ack.ClientID, ack.ID, ack.Sequence, ack.CreatedAt)
	if failure != nil || !found {
		if failure != nil {
			log.Printf("gravar ACK: %v", failure)
		}
		return
	}
	if app.isCurrent(userSession) {
		app.emit(events.MessageUpdated, events.MessageUpdatedPayload{
			ConversationID: message.ConversationID, ClientID: message.ClientID, ID: message.ID, Sequence: message.Sequence,
			Status: message.Status, CreatedAt: message.CreatedAt,
		})
	}
}

// handleServerError trata o envelope error. Com client_id, a mensagem foi recusada: se o problema é definitivo, ela
// sai da fila e vira failed com o motivo em português; se é uma falha interna do servidor, continua na fila e é
// reenviada pela verificação periódica (RetryDue).
func (app *App) handleServerError(userSession *session, data json.RawMessage) {
	var serverErr struct {
		Code     string `json:"code"`
		Message  string `json:"message"`
		ClientID string `json:"client_id"`
	}
	if failure := json.Unmarshal(data, &serverErr); failure != nil {
		log.Printf("error inválido: %s", data)
		return
	}
	log.Printf("erro do servidor: %s %s", serverErr.Code, serverErr.Message)
	if serverErr.ClientID == "" || serverErr.Code == "internal_error" {
		return
	}
	if failure := userSession.queue.Fail(userSession.sessionContext, serverErr.ClientID); failure != nil {
		log.Printf("remover da fila: %v", failure)
	}
	if failure := userSession.cache.UpdateStatus(userSession.sessionContext, serverErr.ClientID, api.StatusFailed); failure != nil {
		log.Printf("marcar falha: %v", failure)
	}
	message, found, failure := userSession.cache.GetMessage(userSession.sessionContext, serverErr.ClientID)
	if failure != nil || !found || !app.isCurrent(userSession) {
		return
	}
	app.emit(events.MessageUpdated, events.MessageUpdatedPayload{
		ConversationID: message.ConversationID, ClientID: message.ClientID, Status: api.StatusFailed,
		CreatedAt: message.CreatedAt, Error: sendErrorText(serverErr.Code),
	})
}

// sendErrorText traduz o código de erro de message.send para o texto exibido abaixo da mensagem. O texto do servidor
// (em inglês) só vai para o log.
func sendErrorText(code string) string {
	switch code {
	case "not_a_member":
		return "Você não participa mais desta conversa."
	case "conversation_not_found", "invalid_conversation_id":
		return "Esta conversa não existe mais."
	case "empty_body":
		return "A mensagem está vazia."
	case "body_too_long":
		return fmt.Sprintf("A mensagem passou do limite de %d caracteres.", maxMessageChars)
	default:
		return "O servidor recusou a mensagem."
	}
}

// endSession para a conexão e fecha o cache. Não apaga a sessão salva.
func (app *App) endSession(userSession *session) {
	userSession.cancel()
	<-userSession.wsDone
	userSession.cache.Close()
}

// forgetSession apaga o token salvo do usuário e o registro de último usuário.
func (app *App) forgetSession(username string) {
	app.apiClient.SetToken("")
	directory, failure := cache.Directory()
	if failure != nil {
		return
	}
	if localCache, failure := cache.Open(cache.PathFor(directory, username)); failure == nil {
		localCache.ClearSession(context.Background())
		localCache.Close()
	}
	cache.ClearLastUser(directory)
}

// expireSession é chamada quando o servidor recusa o token: encerra a sessão e avisa a interface. target indica a
// sessão que recebeu a recusa; nil significa a sessão atual. Uma recusa de sessão antiga é ignorada.
func (app *App) expireSession(target *session) {
	app.mutex.Lock()
	userSession := app.session
	if userSession == nil || userSession.ended || (target != nil && target != userSession) {
		app.mutex.Unlock()
		return
	}
	userSession.ended = true
	app.session = nil
	app.mutex.Unlock()

	app.endSession(userSession)
	app.forgetSession(userSession.user.Username)
	app.emit(events.SessionExpired)
}

func (app *App) current() *session {
	app.mutex.Lock()
	defer app.mutex.Unlock()
	return app.session
}

func (app *App) isCurrent(userSession *session) bool {
	return app.current() == userSession
}

func (app *App) context() context.Context {
	if app.wailsContext == nil {
		return context.Background()
	}
	return app.wailsContext
}

var errNoSession = errors.New("Sua sessão terminou. Entre novamente.")

// friendly traduz um erro da API para uma mensagem para o usuário. byStatus sobrepõe a mensagem de cada status.
func friendly(failure error, byStatus map[int]string) error {
	if errors.Is(failure, api.ErrNetwork) {
		return errors.New("Não foi possível falar com o servidor. Verifique sua conexão e tente novamente.")
	}
	var apiError *api.APIError
	if errors.As(failure, &apiError) {
		if text, found := byStatus[apiError.Status]; found {
			return errors.New(text)
		}
		if apiError.Message != "" {
			return errors.New(apiError.Message)
		}
		if apiError.Status >= 500 {
			return errors.New("O servidor encontrou um problema. Tente novamente em instantes.")
		}
	}
	log.Printf("erro inesperado: %v", failure)
	return errors.New("Algo deu errado. Tente novamente.")
}

// tokenExpired lê o campo exp do JWT sem validar a assinatura (quem valida é o servidor). Um token ilegível é
// tratado como não expirado: o servidor decide na primeira requisição.
func tokenExpired(token string, now time.Time) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	payload, failure := base64.RawURLEncoding.DecodeString(parts[1])
	if failure != nil {
		return false
	}
	var claims struct {
		ExpiresAt int64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.ExpiresAt == 0 {
		return false
	}
	return now.Unix() >= claims.ExpiresAt
}

// fingerprint resume os campos de uma conversa que a interface exibe, para detectar mudanças.
func fingerprint(conversation api.Conversation) string {
	data, _ := json.Marshal(conversation)
	return fmt.Sprintf("%x", data)
}

// nonNil garante que a interface receba [] em vez de null.
func nonNil[Item any](items []Item) []Item {
	if items == nil {
		return []Item{}
	}
	return items
}
