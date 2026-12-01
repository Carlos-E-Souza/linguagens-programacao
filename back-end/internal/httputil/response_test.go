package httputil

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// httptest.NewRecorder é a forma Go de testar um handler sem rede real:
// ele implementa http.ResponseWriter e registra o que foi escrito, para
// conferirmos status, headers e corpo.
func TestWriteJSON(test *testing.T) {
	recorder := httptest.NewRecorder()

	WriteJSON(recorder, http.StatusCreated, map[string]string{"username": "gabriel"})

	if got, want := recorder.Code, http.StatusCreated; got != want {
		test.Errorf("status: got %d, want %d", got, want)
	}
	if got, want := recorder.Header().Get("Content-Type"), "application/json; charset=utf-8"; got != want {
		test.Errorf("Content-Type: got %q, want %q", got, want)
	}
	if got, want := recorder.Body.String(), `{"username":"gabriel"}`; got != want {
		test.Errorf("body: got %q, want %q", got, want)
	}
}

func TestWriteError(test *testing.T) {
	recorder := httptest.NewRecorder()

	WriteError(recorder, http.StatusForbidden, "not_a_member", "you are not a member of this conversation")

	if got, want := recorder.Code, http.StatusForbidden; got != want {
		test.Errorf("status: got %d, want %d", got, want)
	}

	var body ErrorBody
	if failure := json.Unmarshal(recorder.Body.Bytes(), &body); failure != nil {
		test.Fatalf("response is not valid JSON: %v", failure)
	}
	if got, want := body.Code, "not_a_member"; got != want {
		test.Errorf("code: got %q, want %q", got, want)
	}
	if body.Message == "" {
		test.Error("message must not be empty")
	}
}

func TestReadJSON(test *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"valid", `{"username":"gabriel","password":"secret123"}`, false},
		{"unknown field", `{"username":"gabriel","typo":"x"}`, true},
		{"malformed json", `{"username":`, true},
		{"two values", `{"username":"a"} {"username":"b"}`, true},
		{"empty body", ``, true},
	}

	for _, testCase := range cases {
		test.Run(testCase.name, func(test *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(testCase.body))
			recorder := httptest.NewRecorder()

			var destination struct {
				Username string `json:"username"`
				Password string `json:"password"`
			}
			failure := ReadJSON(recorder, request, &destination)

			if (failure != nil) != testCase.wantErr {
				test.Errorf("ReadJSON() error = %v, wantErr = %v", failure, testCase.wantErr)
			}
		})
	}
}

// TestReadJSONRejectsOversizedBody prova que o limite do MaxBytesReader funciona.
func TestReadJSONRejectsOversizedBody(test *testing.T) {
	huge := `{"username":"` + strings.Repeat("a", maxRequestBody+1) + `"}`
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(huge))
	recorder := httptest.NewRecorder()

	var destination struct {
		Username string `json:"username"`
	}
	if failure := ReadJSON(recorder, request, &destination); failure == nil {
		test.Fatal("expected an error for a body larger than the limit")
	}
}
