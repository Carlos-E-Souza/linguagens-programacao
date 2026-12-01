package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// newTestServer cria um servidor falso e um cliente apontando para ele.
func newTestServer(test *testing.T, handler http.HandlerFunc) *Client {
	test.Helper()
	server := httptest.NewServer(handler)
	test.Cleanup(server.Close)
	return NewClient(server.URL)
}

func TestLoginSendsCredentialsAndDecodesResponse(test *testing.T) {
	client := newTestServer(test, func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != "/api/auth/login" {
			test.Errorf("requisição inesperada: %s %s", request.Method, request.URL.Path)
		}
		if got := request.Header.Get("Authorization"); got != "" {
			test.Errorf("login não deve enviar Authorization, recebeu %q", got)
		}
		var body map[string]string
		if failure := json.NewDecoder(request.Body).Decode(&body); failure != nil {
			test.Fatal(failure)
		}
		if body["username"] != "ana" || body["password"] != "segredo123" {
			test.Errorf("corpo inesperado: %v", body)
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.Write([]byte(`{"token":"abc","user":{"id":7,"username":"ana","display_name":"Ana"}}`))
	})

	response, failure := client.Login(context.Background(), "ana", "segredo123")
	if failure != nil {
		test.Fatal(failure)
	}
	if response.Token != "abc" || response.User.ID != 7 || response.User.DisplayName != "Ana" {
		test.Errorf("resposta inesperada: %+v", response)
	}
}

func TestRequestSendsBearerToken(test *testing.T) {
	client := newTestServer(test, func(writer http.ResponseWriter, request *http.Request) {
		if got := request.Header.Get("Authorization"); got != "Bearer tok" {
			test.Errorf("Authorization = %q", got)
		}
		if request.URL.Query().Get("before") != "40" || request.URL.Query().Get("limit") != "20" {
			test.Errorf("query inesperada: %s", request.URL.RawQuery)
		}
		writer.Write([]byte(`[{"id":1,"conversation_id":3,"sequence":39,"body":"oi"}]`))
	})
	client.SetToken("tok")

	messages, failure := client.ListMessages(context.Background(), 3, 40, 20)
	if failure != nil {
		test.Fatal(failure)
	}
	if len(messages) != 1 || messages[0].Sequence != 39 {
		test.Errorf("mensagens inesperadas: %+v", messages)
	}
}

func TestErrorResponseBecomesAPIError(test *testing.T) {
	cases := map[string]string{
		"plano":    `{"code":"username_taken","message":"Nome de usuário já existe"}`,
		"aninhado": `{"error":{"code":"username_taken","message":"Nome de usuário já existe"}}`,
	}
	for name, body := range cases {
		test.Run(name, func(test *testing.T) {
			client := newTestServer(test, func(writer http.ResponseWriter, request *http.Request) {
				writer.WriteHeader(http.StatusConflict)
				writer.Write([]byte(body))
			})
			_, failure := client.Register(context.Background(), "ana", "Ana", "segredo123")
			var apiError *APIError
			if !errors.As(failure, &apiError) {
				test.Fatalf("esperava APIError, veio %v", failure)
			}
			if apiError.Status != 409 || apiError.Code != "username_taken" || apiError.Message == "" {
				test.Errorf("erro inesperado: %+v", apiError)
			}
		})
	}
}

func TestUnauthorizedCallsHookOnlyWhenAuthenticated(test *testing.T) {
	client := newTestServer(test, func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusUnauthorized)
	})
	calls := 0
	client.OnUnauthorized = func() { calls++ }

	// Login sem token: 401 significa credenciais inválidas, não sessão expirada.
	if _, failure := client.Login(context.Background(), "ana", "errada"); !IsStatus(failure, 401) {
		test.Fatalf("esperava 401, veio %v", failure)
	}
	if calls != 0 {
		test.Fatalf("hook chamado no login: %d", calls)
	}

	client.SetToken("expirado")
	if _, failure := client.ListConversations(context.Background()); !IsStatus(failure, 401) {
		test.Fatalf("esperava 401, veio %v", failure)
	}
	if calls != 1 {
		test.Fatalf("hook chamado %d vezes, esperava 1", calls)
	}
}

func TestNetworkFailureBecomesErrNetwork(test *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()

	_, failure := NewClient(url).ListConversations(context.Background())
	if !errors.Is(failure, ErrNetwork) {
		test.Fatalf("esperava ErrNetwork, veio %v", failure)
	}
}

func TestEndpointsUseExpectedRoutes(test *testing.T) {
	var got []string
	client := newTestServer(test, func(writer http.ResponseWriter, request *http.Request) {
		got = append(got, request.Method+" "+request.URL.RequestURI())
		switch request.Method {
		case http.MethodDelete:
			writer.WriteHeader(http.StatusNoContent)
		case http.MethodPost:
			writer.Write([]byte(`{"id":5,"type":"group","name":"Equipe"}`))
		default:
			writer.Write([]byte(`[]`))
		}
	})
	requestContext := context.Background()
	client.SearchUsers(requestContext, "a b")
	client.CreateConversation(requestContext, ConversationGroup, "Equipe", []int64{2, 3})
	client.AddMembers(requestContext, 5, []int64{4})
	client.RemoveMember(requestContext, 5, 4)
	client.ListMessages(requestContext, 5, 0, 0)

	want := []string{
		"GET /api/users?search=a+b",
		"POST /api/conversations",
		"POST /api/conversations/5/members",
		"DELETE /api/conversations/5/members/4",
		"GET /api/conversations/5/messages",
	}
	if len(got) != len(want) {
		test.Fatalf("rotas = %v", got)
	}
	for index := range want {
		if got[index] != want[index] {
			test.Errorf("rota %d = %q, esperava %q", index, got[index], want[index])
		}
	}
}
