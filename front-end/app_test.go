package main

import (
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/front-end/internal/api"
)

func sequencesOf(values ...int64) []api.Message {
	messages := make([]api.Message, len(values))
	for index, value := range values {
		messages[index] = api.Message{Sequence: value}
	}
	return messages
}

func TestPageComplete(test *testing.T) {
	cases := []struct {
		name     string
		messages []api.Message
		upper    int64
		limit    int
		want     bool
	}{
		{"conversa vazia", nil, 1, 50, true},
		{"página cheia", sequencesOf(8, 9, 10), 11, 3, true},
		{"chega na primeira", sequencesOf(1, 2, 3), 4, 50, true},
		{"falta a mais recente", sequencesOf(1, 2), 4, 50, false},
		{"buraco no meio", sequencesOf(1, 3, 4), 5, 50, false},
		{"incompleta sem chegar na primeira", sequencesOf(5, 6), 7, 50, false},
		{"pendente no fim é ignorada", sequencesOf(1, 2, 0), 3, 50, true},
	}
	for _, testCase := range cases {
		if got := pageComplete(testCase.messages, testCase.upper, testCase.limit); got != testCase.want {
			test.Errorf("%s: pageComplete = %v, esperava %v", testCase.name, got, testCase.want)
		}
	}
}

func TestTokenExpired(test *testing.T) {
	now := time.Unix(1_000_000, 0)
	token := func(expiresAt int64) string {
		payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"sub":"1","exp":%d}`, expiresAt)))
		return "h." + payload + ".s"
	}
	if tokenExpired(token(now.Unix()+60), now) {
		test.Error("token válido tratado como expirado")
	}
	if !tokenExpired(token(now.Unix()-1), now) {
		test.Error("token vencido tratado como válido")
	}
	if tokenExpired("ilegivel", now) {
		test.Error("token ilegível deve ficar para o servidor decidir")
	}
}
