package httputil

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/coder/websocket"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/auth"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/config"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/db"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/hub"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/ws"
)

// maxSearchResults limita quantos usuários uma busca devolve. Sem limite,
// um termo amplo como "a" serializaria a tabela de usuários inteira.
const maxSearchResults = 20

// defaultMessagePage e maxMessagePage limitam a paginação do histórico de
// mensagens: o padrão mantém pequena a primeira carga, o máximo impede um
// cliente de pedir a conversa inteira de uma vez.
const (
	defaultMessagePage = 50
	maxMessagePage     = 100
)

// Presence informa quais usuários têm uma conexão aberta agora. O hub a
// implementa; mantê-la como interface aqui faz a camada HTTP não depender
// do pacote hub.
type Presence interface {
	IsOnline(userID int64) bool
}

// TokenValidator valida um bearer token bruto e devolve o ID do usuário.
// Espelha middleware.TokenValidator; a camada HTTP declara a própria cópia
// para que httputil e middleware não importem um ao outro.
type TokenValidator interface {
	ValidateToken(rawText string) (int64, error)
}

// Server guarda as dependências comuns a todos os handlers HTTP.
//
// Os handlers são métodos deste tipo, e não funções soltas, para que as
// dependências viajem com eles. Não há estado global, o que torna cada
// handler testável isoladamente.
type Server struct {
	configuration config.Config
	store         *db.Store
	hasher        *auth.Hasher
	issuer        *auth.TokenIssuer
	validator     TokenValidator
	presence      Presence
	hub           RealtimeHub
}

// RealtimeHub é a parte do hub de que a camada HTTP precisa: abrir
// conexões, registrá-las e enviar notificações originadas no REST.
type RealtimeHub interface {
	NewClient(userID int64, connection *websocket.Conn) *hub.Client
	Register(client *hub.Client)
	Unregister(client *hub.Client)
	Submit(requestContext context.Context, client *hub.Client, envelope ws.Envelope, rawSize int) error
	IsOnline(userID int64) bool
	Notify(requestContext context.Context, notification hub.Notification)
}

// SetHub conecta o hub de tempo real. É definido depois da construção
// porque o próprio hub precisa do store, e porque os testes que não
// exercitam o caminho WebSocket podem deixá-lo nil.
func (server *Server) SetHub(realtimeHub RealtimeHub) {
	server.hub = realtimeHub
	server.presence = realtimeHub
}

// NewServer monta a camada HTTP.
func NewServer(configuration config.Config, store *db.Store, hasher *auth.Hasher, issuer *auth.TokenIssuer) *Server {
	return &Server{
		configuration: configuration,
		store:         store,
		hasher:        hasher,
		issuer:        issuer,
		validator:     issuer,
	}
}

// SetPresence conecta a fonte de presença usada para marcar usuários e
// membros com seu estado online.
func (server *Server) SetPresence(presence Presence) {
	server.presence = presence
}

// isOnline informa o estado online de um usuário, com false como padrão
// quando nenhuma fonte de presença está conectada.
func (server *Server) isOnline(userID int64) bool {
	if server.presence == nil {
		return false
	}
	return server.presence.IsOnline(userID)
}

// Routes monta o roteador com todos os endpoints registrados.
//
// Os padrões do Go 1.22+ trazem o método e os curingas, então o próprio
// mux rejeita um método errado com 405 e o handler lê o curinga com
// request.PathValue. Nenhum roteador de terceiros é necessário.
//
// A autenticação é aplicada aqui como um invólucro da subárvore protegida,
// e não dentro de cada handler, então deixar uma rota nova desprotegida
// é um ato deliberado, e não um descuido.
func (server *Server) Routes() http.Handler {
	router := http.NewServeMux()

	// Públicas.
	router.HandleFunc("GET /api/health", server.handleHealth)
	router.HandleFunc("GET /ws", server.handleWS)
	router.HandleFunc("POST /api/auth/register", server.handleRegister)
	router.HandleFunc("POST /api/auth/login", server.handleLogin)

	// Protegidas: tudo abaixo exige um bearer token válido.
	protected := http.NewServeMux()
	protected.HandleFunc("GET /api/users", server.handleSearchUsers)
	protected.HandleFunc("GET /api/conversations", server.handleListConversations)
	protected.HandleFunc("POST /api/conversations", server.handleCreateConversation)
	protected.HandleFunc("POST /api/conversations/{id}/members", server.handleAddMembers)
	protected.HandleFunc("DELETE /api/conversations/{id}/members/{userId}", server.handleRemoveMember)
	protected.HandleFunc("GET /api/conversations/{id}/messages", server.handleListMessages)

	router.Handle("/api/users", server.authenticate(protected))
	router.Handle("/api/users/", server.authenticate(protected))
	router.Handle("/api/conversations", server.authenticate(protected))
	router.Handle("/api/conversations/", server.authenticate(protected))

	return router
}

// contextKey é um tipo não exportado para a chave de contexto do ID do
// usuário, para que não colida com uma chave definida por outro pacote.
type contextKey struct{}

// userIDKey é onde o ID do usuário autenticado fica guardado.
var userIDKey = contextKey{}

// authenticate rejeita requisições sem um bearer token válido e guarda o
// ID do usuário no contexto da requisição.
//
// Isto duplica middleware.Authenticate por necessidade: middleware importa
// httputil para as respostas de erro, então httputil não pode importar
// middleware de volta sem um ciclo. A camada HTTP tem a própria cópia e
// UserFromContext a lê.
func (server *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if server.validator == nil {
			WriteError(writer, http.StatusServiceUnavailable,
				"not_configured", "authentication is not configured")
			return
		}

		rawText, failure := auth.BearerToken(request.Header.Get("Authorization"))
		if failure != nil {
			WriteError(writer, http.StatusUnauthorized,
				"unauthorized", "missing or malformed authorization header")
			return
		}

		userID, failure := server.validator.ValidateToken(rawText)
		if failure != nil {
			WriteError(writer, http.StatusUnauthorized,
				"unauthorized", "invalid or expired token")
			return
		}

		requestContext := context.WithValue(request.Context(), userIDKey, userID)
		next.ServeHTTP(writer, request.WithContext(requestContext))
	})
}

// UserFromContext devolve o ID do usuário autenticado e se ele estava
// presente. Os handlers respondem 401 quando ele falta, o que indica uma
// rota registrada fora da subárvore protegida.
func UserFromContext(requestContext context.Context) (int64, bool) {
	userID, found := requestContext.Value(userIDKey).(int64)
	return userID, found
}

// currentUser obtém o ID do usuário autenticado ou escreve 401 e devolve
// false, o que mantém idênticas as primeiras linhas de todo handler.
func (server *Server) currentUser(writer http.ResponseWriter, request *http.Request) (int64, bool) {
	userID, found := UserFromContext(request.Context())
	if !found {
		WriteError(writer, http.StatusUnauthorized, "unauthorized", "authentication required")
		return 0, false
	}
	return userID, true
}

// logRequestError registra uma falha ocorrida ao tratar uma requisição,
// para que um 500 nos logs possa ser rastreado até a causa.
func logRequestError(request *http.Request, code string, failure error) {
	slog.Error("request failed",
		"code", code,
		"method", request.Method,
		"path", request.URL.Path,
		"error", failure,
	)
}
