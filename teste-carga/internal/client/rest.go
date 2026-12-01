// Pacote client fala com o servidor de chat: chamadas REST de preparação
// (cadastro, login, conversas) e uma conexão WebSocket por usuário simulado.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// ErrGroupMismatch indica um grupo com o nome planejado mas outros membros,
// sobra de uma execução com semente ou tamanhos diferentes.
var ErrGroupMismatch = errors.New("grupo existente com membros diferentes do plano; rode `make load-reset` para recomeçar com banco limpo")

// REST é um cliente mínimo da API HTTP do servidor.
type REST struct {
	BaseURL string
	HTTP    *http.Client
}

// RemoteMember é um membro como devolvido por GET /api/conversations.
type RemoteMember struct {
	UserID int64 `json:"user_id"`
}

// RemoteConversation é uma conversa como devolvida por GET /api/conversations.
type RemoteConversation struct {
	ID      int64          `json:"id"`
	Type    string         `json:"type"`
	Name    string         `json:"name"`
	Members []RemoteMember `json:"members"`
}

// apiError é o corpo de erro padrão do servidor.
type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// statusError é devolvido quando o servidor responde fora da faixa 2xx.
type statusError struct {
	status  int
	body    apiError
	rawBody string
}

func (statusErr *statusError) Error() string {
	return fmt.Sprintf("servidor respondeu %d: %s", statusErr.status, statusErr.rawBody)
}

// do envia uma requisição JSON e decodifica a resposta em out (se não nil).
func (restClient *REST) do(requestContext context.Context, method, path, token string, input, result any) error {
	var body io.Reader
	if input != nil {
		data, failure := json.Marshal(input)
		if failure != nil {
			return failure
		}
		body = bytes.NewReader(data)
	}
	httpRequest, failure := http.NewRequestWithContext(requestContext, method, strings.TrimRight(restClient.BaseURL, "/")+path, body)
	if failure != nil {
		return failure
	}
	if input != nil {
		httpRequest.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		httpRequest.Header.Set("Authorization", "Bearer "+token)
	}
	httpClient := restClient.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	response, failure := httpClient.Do(httpRequest)
	if failure != nil {
		return failure
	}
	defer response.Body.Close()
	data, failure := io.ReadAll(response.Body)
	if failure != nil {
		return failure
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		statusErr := &statusError{status: response.StatusCode, rawBody: strings.TrimSpace(string(data))}
		_ = json.Unmarshal(data, &statusErr.body)
		return statusErr
	}
	if result == nil {
		return nil
	}
	if failure := json.Unmarshal(data, result); failure != nil {
		return fmt.Errorf("decodificar resposta de %s %s: %w", method, path, failure)
	}
	return nil
}

// EnsureUser cadastra o usuário; se ele já existe, devolve created=false sem erro.
func (restClient *REST) EnsureUser(requestContext context.Context, username, password string) (bool, error) {
	failure := restClient.do(requestContext, http.MethodPost, "/api/auth/register", "", map[string]string{
		"username": username, "display_name": username, "password": password,
	}, nil)
	var statusErr *statusError
	if errors.As(failure, &statusErr) && statusErr.status == http.StatusConflict && statusErr.body.Code == "username_taken" {
		return false, nil
	}
	if failure != nil {
		return false, fmt.Errorf("cadastrar %s: %w", username, failure)
	}
	return true, nil
}

// Login devolve o token JWT e o id do usuário.
func (restClient *REST) Login(requestContext context.Context, username, password string) (string, int64, error) {
	var response struct {
		Token string `json:"token"`
		User  struct {
			ID int64 `json:"id"`
		} `json:"user"`
	}
	if failure := restClient.do(requestContext, http.MethodPost, "/api/auth/login", "", map[string]string{
		"username": username, "password": password,
	}, &response); failure != nil {
		return "", 0, fmt.Errorf("login de %s: %w", username, failure)
	}
	return response.Token, response.User.ID, nil
}

// ListConversations lista as conversas do dono do token, com membros.
func (restClient *REST) ListConversations(requestContext context.Context, token string) ([]RemoteConversation, error) {
	var conversations []RemoteConversation
	if failure := restClient.do(requestContext, http.MethodGet, "/api/conversations", token, nil, &conversations); failure != nil {
		return nil, fmt.Errorf("listar conversas: %w", failure)
	}
	return conversations, nil
}

// CreateConversation cria uma conversa; members não inclui o criador. Para
// "direct" o servidor devolve a conversa existente se o par já tiver uma.
func (restClient *REST) CreateConversation(requestContext context.Context, token, kind, name string, members []int64) (int64, error) {
	var response struct {
		ID int64 `json:"id"`
	}
	if failure := restClient.do(requestContext, http.MethodPost, "/api/conversations", token, map[string]any{
		"type": kind, "name": name, "members": members,
	}, &response); failure != nil {
		return 0, fmt.Errorf("criar conversa %s %q: %w", kind, name, failure)
	}
	return response.ID, nil
}

// EnsureGroup procura em existing o grupo chamado name. Se achar com o mesmo
// conjunto de membros, devolve seu id; com membros diferentes, ErrGroupMismatch;
// se não achar, found=false e o chamador deve criá-lo.
func EnsureGroup(existing []RemoteConversation, name string, members []int64) (int64, bool, error) {
	want := slices.Clone(members)
	slices.Sort(want)
	for _, conversation := range existing {
		if conversation.Type != "group" || conversation.Name != name {
			continue
		}
		got := make([]int64, 0, len(conversation.Members))
		for _, member := range conversation.Members {
			got = append(got, member.UserID)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			return 0, false, fmt.Errorf("%s: %w", name, ErrGroupMismatch)
		}
		return conversation.ID, true, nil
	}
	return 0, false, nil
}

// WSURL converte a URL HTTP do servidor na URL do endpoint /ws.
func WSURL(serverURL string) (string, error) {
	parsedURL, failure := url.Parse(serverURL)
	if failure != nil {
		return "", failure
	}
	switch parsedURL.Scheme {
	case "http":
		parsedURL.Scheme = "ws"
	case "https":
		parsedURL.Scheme = "wss"
	default:
		return "", fmt.Errorf("esquema %q não suportado (use http ou https)", parsedURL.Scheme)
	}
	parsedURL.Path = "/ws"
	return parsedURL.String(), nil
}
