package httputil

import (
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/auth"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/db"
	"github.com/Carlos-E-Souza/linguagens-programacao/back-end/internal/models"
)

// usernamePattern restringe os usernames a letras minúsculas, dígitos e
// sublinhado. A restrição mantém menções e URLs previsíveis e evita
// surpresas de normalização Unicode num índice UNIQUE.
var usernamePattern = regexp.MustCompile(`^[a-z0-9_]{3,32}$`)

// maxDisplayNameLength limita o nome de exibição para que ele não sirva
// para inundar a tela de um cliente com megabytes de texto.
const maxDisplayNameLength = 64

// registerRequest é o corpo de POST /api/auth/register.
type registerRequest struct {
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Password    string `json:"password"`
}

// loginRequest é o corpo de POST /api/auth/login.
type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// loginResponse é o que um login bem-sucedido devolve. É o único lugar
// em que o cliente recebe o token, e o objeto do usuário não traz hash.
type loginResponse struct {
	Token string      `json:"token"`
	User  models.User `json:"user"`
}

// handleHealth responde GET /api/health. Não tem dependências, então não
// pode falhar por um motivo que não seja o processo estar fora do ar.
func (server *Server) handleHealth(writer http.ResponseWriter, request *http.Request) {
	WriteJSON(writer, http.StatusOK, map[string]string{"status": "ok"})
}

// handleRegister cria uma conta.
func (server *Server) handleRegister(writer http.ResponseWriter, request *http.Request) {
	var requestBody registerRequest
	if failure := ReadJSON(writer, request, &requestBody); failure != nil {
		WriteError(writer, http.StatusBadRequest, "invalid_body", failure.Error())
		return
	}

	requestBody.Username = strings.ToLower(strings.TrimSpace(requestBody.Username))
	requestBody.DisplayName = strings.TrimSpace(requestBody.DisplayName)

	if !usernamePattern.MatchString(requestBody.Username) {
		WriteError(writer, http.StatusBadRequest, "invalid_username",
			"username must be 3-32 characters of lowercase letters, digits or underscore")
		return
	}
	if requestBody.DisplayName == "" || len(requestBody.DisplayName) > maxDisplayNameLength {
		WriteError(writer, http.StatusBadRequest, "invalid_display_name",
			"display_name is required and must be at most 64 characters")
		return
	}

	hash, failure := server.hasher.HashPassword(requestBody.Password)
	if failure != nil {
		if errors.Is(failure, auth.ErrWeakPassword) {
			WriteError(writer, http.StatusBadRequest, "weak_password", failure.Error())
			return
		}
		WriteError(writer, http.StatusBadRequest, "invalid_password", failure.Error())
		return
	}

	user, failure := server.store.CreateUser(request.Context(), requestBody.Username, requestBody.DisplayName, hash)
	if failure != nil {
		if errors.Is(failure, db.ErrConflict) {
			WriteError(writer, http.StatusConflict, "username_taken", "that username is already taken")
			return
		}
		logRequestError(request, "create_user", failure)
		WriteError(writer, http.StatusInternalServerError, "internal_error", "could not create the account")
		return
	}

	WriteJSON(writer, http.StatusCreated, user)
}

// handleLogin confere as credenciais e devolve um token.
func (server *Server) handleLogin(writer http.ResponseWriter, request *http.Request) {
	var requestBody loginRequest
	if failure := ReadJSON(writer, request, &requestBody); failure != nil {
		WriteError(writer, http.StatusBadRequest, "invalid_body", failure.Error())
		return
	}

	requestBody.Username = strings.ToLower(strings.TrimSpace(requestBody.Username))

	// Os dois modos de falha respondem igual: revelar que um username não
	// existe permitiria a um atacante enumerar contas.
	unauthorized := func() {
		WriteError(writer, http.StatusUnauthorized, "invalid_credentials", "invalid username or password")
	}

	user, failure := server.store.GetUserByUsername(request.Context(), requestBody.Username)
	if failure != nil {
		if errors.Is(failure, db.ErrNotFound) {
			// Calcular o hash mesmo assim mantém o tempo de resposta
			// parecido exista ou não a conta, então o tempo também não a
			// revela.
			_ = server.hasher.CheckPassword("$2a$10$invalidinvalidinvalidinvalidinvalidinvalidinvalidinvalidinv", requestBody.Password)
			unauthorized()
			return
		}
		logRequestError(request, "get_user_by_username", failure)
		WriteError(writer, http.StatusInternalServerError, "internal_error", "could not complete the login")
		return
	}

	if failure := server.hasher.CheckPassword(user.PasswordHash, requestBody.Password); failure != nil {
		unauthorized()
		return
	}

	if server.issuer == nil {
		WriteError(writer, http.StatusServiceUnavailable, "not_configured", "token issuing is not configured")
		return
	}

	token, failure := server.issuer.GenerateToken(user.ID)
	if failure != nil {
		logRequestError(request, "generate_token", failure)
		WriteError(writer, http.StatusInternalServerError, "internal_error", "could not issue a token")
		return
	}

	slog.Info("user logged in", "user_id", user.ID, "username", user.Username)

	WriteJSON(writer, http.StatusOK, loginResponse{Token: token, User: user})
}
