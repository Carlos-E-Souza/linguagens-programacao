package middleware

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// stubValidator faz o papel de auth.TokenIssuer para que o middleware seja
// testado sem gerar JWTs reais.
type stubValidator struct {
	userID  int64
	failure error
}

func (validator stubValidator) ValidateToken(rawText string) (int64, error) {
	if validator.failure != nil {
		return 0, validator.failure
	}
	return validator.userID, nil
}

// echoUserID é um handler protegido que informa o ID de usuário que
// recebeu, para o teste provar que o valor passou pelo contexto.
func echoUserID(writer http.ResponseWriter, request *http.Request) {
	userID, found := UserFromContext(request.Context())
	if !found {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	_ = json.NewEncoder(writer).Encode(map[string]int64{"user_id": userID})
}

func TestAuthenticateAcceptsValidToken(test *testing.T) {
	handler := Authenticate(stubValidator{userID: 7})(http.HandlerFunc(echoUserID))

	request := httptest.NewRequest(http.MethodGet, "/api/users", nil)
	request.Header.Set("Authorization", "Bearer valid.token.here")

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	if got, want := recorder.Code, http.StatusOK; got != want {
		test.Fatalf("status: got %d, want %d", got, want)
	}

	var body map[string]int64
	if failure := json.Unmarshal(recorder.Body.Bytes(), &body); failure != nil {
		test.Fatalf("response is not valid JSON: %v", failure)
	}
	if got, want := body["user_id"], int64(7); got != want {
		test.Errorf("user id in context: got %d, want %d", got, want)
	}
}

func TestAuthenticateRejectsBadRequests(test *testing.T) {
	cases := []struct {
		name   string
		header string
		stub   stubValidator
	}{
		{"missing header", "", stubValidator{userID: 1}},
		{"wrong scheme", "Basic abc", stubValidator{userID: 1}},
		{"no token after scheme", "Bearer ", stubValidator{userID: 1}},
		{"invalid token", "Bearer bad", stubValidator{failure: errors.New("invalid")}},
		{"expired token", "Bearer old", stubValidator{failure: errors.New("expired")}},
	}

	for _, testCase := range cases {
		test.Run(testCase.name, func(test *testing.T) {
			handler := Authenticate(testCase.stub)(http.HandlerFunc(echoUserID))

			request := httptest.NewRequest(http.MethodGet, "/api/users", nil)
			if testCase.header != "" {
				request.Header.Set("Authorization", testCase.header)
			}

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)

			if got, want := recorder.Code, http.StatusUnauthorized; got != want {
				test.Errorf("status: got %d, want %d", got, want)
			}
		})
	}
}

// TestUserFromContextWithoutMiddleware documenta a falha que um erro de
// roteamento produziria.
func TestUserFromContextWithoutMiddleware(test *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/", nil)

	if _, found := UserFromContext(request.Context()); found {
		test.Error("expected no user id in a bare request context")
	}
}
