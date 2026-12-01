package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// requestTimeout é o tempo máximo de cada requisição REST.
const requestTimeout = 10 * time.Second

// ErrNetwork indica que o servidor não pôde ser alcançado (sem rede, servidor desligado, timeout).
var ErrNetwork = errors.New("api: servidor indisponível")

// APIError é uma resposta de erro do servidor (status 4xx ou 5xx).
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (apiError *APIError) Error() string {
	if apiError.Message != "" {
		return fmt.Sprintf("api: %d %s: %s", apiError.Status, apiError.Code, apiError.Message)
	}
	return fmt.Sprintf("api: status %d", apiError.Status)
}

// IsStatus informa se failure é um APIError com o status indicado.
func IsStatus(failure error, status int) bool {
	var apiError *APIError
	return errors.As(failure, &apiError) && apiError.Status == status
}

// Client é o cliente da API REST do servidor. É seguro para uso concorrente.
type Client struct {
	baseURL string
	http    *http.Client

	mutex sync.RWMutex
	token string

	// OnUnauthorized é chamada quando uma requisição autenticada recebe 401 (token expirado ou inválido).
	OnUnauthorized func()
}

// NewClient cria um cliente para o servidor em baseURL (ex.: http://localhost:8080).
func NewClient(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: requestTimeout},
	}
}

// SetToken define o token enviado no header Authorization. Um token vazio desativa a autenticação.
func (client *Client) SetToken(token string) {
	client.mutex.Lock()
	client.token = token
	client.mutex.Unlock()
}

// Token devolve o token atual.
func (client *Client) Token() string {
	client.mutex.RLock()
	defer client.mutex.RUnlock()
	return client.token
}

// Register cadastra um usuário (POST /api/auth/register).
func (client *Client) Register(requestContext context.Context, username, displayName, password string) (User, error) {
	body := map[string]string{"username": username, "display_name": displayName, "password": password}
	var user User
	failure := client.request(requestContext, http.MethodPost, "/api/auth/register", body, &user)
	return user, failure
}

// Login autentica o usuário (POST /api/auth/login). Não altera o token do cliente; quem chama decide guardá-lo.
func (client *Client) Login(requestContext context.Context, username, password string) (LoginResponse, error) {
	body := map[string]string{"username": username, "password": password}
	var response LoginResponse
	failure := client.request(requestContext, http.MethodPost, "/api/auth/login", body, &response)
	return response, failure
}

// SearchUsers busca usuários por nome (GET /api/users?search=).
func (client *Client) SearchUsers(requestContext context.Context, term string) ([]User, error) {
	var users []User
	failure := client.request(requestContext, http.MethodGet, "/api/users?search="+url.QueryEscape(term), nil, &users)
	return users, failure
}

// ListConversations lista as conversas do usuário (GET /api/conversations).
func (client *Client) ListConversations(requestContext context.Context) ([]Conversation, error) {
	var conversations []Conversation
	failure := client.request(requestContext, http.MethodGet, "/api/conversations", nil, &conversations)
	return conversations, failure
}

// CreateConversation cria uma conversa (POST /api/conversations). Para "direct", o servidor devolve a existente
// quando já houver uma com o mesmo usuário.
func (client *Client) CreateConversation(requestContext context.Context, kind, name string, members []int64) (Conversation, error) {
	body := map[string]any{"type": kind, "members": members}
	if name != "" {
		body["name"] = name
	}
	var conversation Conversation
	failure := client.request(requestContext, http.MethodPost, "/api/conversations", body, &conversation)
	return conversation, failure
}

// AddMembers adiciona membros a um grupo (POST /api/conversations/{id}/members).
func (client *Client) AddMembers(requestContext context.Context, conversationID int64, members []int64) error {
	path := fmt.Sprintf("/api/conversations/%d/members", conversationID)
	return client.request(requestContext, http.MethodPost, path, map[string]any{"members": members}, nil)
}

// RemoveMember remove um membro de um grupo ou faz o próprio usuário sair
// (DELETE /api/conversations/{id}/members/{userId}).
func (client *Client) RemoveMember(requestContext context.Context, conversationID, userID int64) error {
	path := fmt.Sprintf("/api/conversations/%d/members/%d", conversationID, userID)
	return client.request(requestContext, http.MethodDelete, path, nil, nil)
}

// ListMessages busca o histórico de uma conversa em ordem crescente de sequência
// (GET /api/conversations/{id}/messages). before = 0 pede as mais recentes.
func (client *Client) ListMessages(requestContext context.Context, conversationID, before int64, limit int) ([]Message, error) {
	query := url.Values{}
	if before > 0 {
		query.Set("before", strconv.FormatInt(before, 10))
	}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	path := fmt.Sprintf("/api/conversations/%d/messages", conversationID)
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	var messages []Message
	failure := client.request(requestContext, http.MethodGet, path, nil, &messages)
	return messages, failure
}

// request serializa body em JSON, envia a requisição com o token e decodifica a resposta em out (se não for nil).
// Respostas de erro viram *APIError; falhas de rede viram ErrNetwork.
func (client *Client) request(requestContext context.Context, method, path string, body, result any) error {
	var reader io.Reader
	if body != nil {
		data, failure := json.Marshal(body)
		if failure != nil {
			return fmt.Errorf("api: serializar corpo: %w", failure)
		}
		reader = bytes.NewReader(data)
	}

	request, failure := http.NewRequestWithContext(requestContext, method, client.baseURL+path, reader)
	if failure != nil {
		return fmt.Errorf("api: criar requisição: %w", failure)
	}
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	token := client.Token()
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}

	response, failure := client.http.Do(request)
	if failure != nil {
		if requestContext.Err() != nil {
			return requestContext.Err()
		}
		return fmt.Errorf("%w: %v", ErrNetwork, failure)
	}
	defer response.Body.Close()

	if response.StatusCode >= 400 {
		apiError := decodeError(response)
		// Só uma requisição autenticada indica sessão expirada; o 401 do login é "credenciais inválidas".
		if response.StatusCode == http.StatusUnauthorized && token != "" && client.OnUnauthorized != nil {
			client.OnUnauthorized()
		}
		return apiError
	}

	if result == nil || response.StatusCode == http.StatusNoContent {
		return nil
	}
	if failure := json.NewDecoder(response.Body).Decode(result); failure != nil {
		return fmt.Errorf("api: decodificar resposta de %s %s: %w", method, path, failure)
	}
	return nil
}

// decodeError lê o corpo de erro do servidor. Aceita {"code","message"} e {"error":{"code","message"}}.
func decodeError(response *http.Response) *APIError {
	apiError := &APIError{Status: response.StatusCode}
	data, failure := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if failure != nil || len(data) == 0 {
		return apiError
	}
	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Error   *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &body) != nil {
		return apiError
	}
	apiError.Code, apiError.Message = body.Code, body.Message
	if body.Error != nil {
		apiError.Code, apiError.Message = body.Error.Code, body.Error.Message
	}
	return apiError
}
