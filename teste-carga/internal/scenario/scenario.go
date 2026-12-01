// Pacote scenario monta a topologia do teste de carga: quais usuários
// existem e quais conversas diretas e grupos os ligam.
//
// A topologia é determinística (mesma Config gera o mesmo Plan), o que
// permite reaproveitar usuários e grupos entre execuções.
package scenario

import (
	"errors"
	"fmt"
	"math/rand"
	"regexp"
)

// Tipos de conversa, iguais aos do servidor.
const (
	KindDirect = "direct"
	KindGroup  = "group"
)

var usernamePattern = regexp.MustCompile(`^[a-z0-9_]{3,32}$`)

// Config descreve a topologia desejada.
type Config struct {
	Prefix        string
	Users         int
	DirectPerUser int   // cada usuário i conversa com i+1..i+DirectPerUser (em anel)
	GroupSizes    []int // um grupo por item
	Seed          int64 // sorteio dos membros dos grupos
}

// Conversation é uma conversa planejada; Members são índices de usuário.
type Conversation struct {
	Kind    string
	Name    string // só para grupos
	Members []int
}

// Plan é a topologia completa. ByUser[i] lista os índices em Conversations
// das quais o usuário i participa.
type Plan struct {
	Usernames     []string
	Conversations []Conversation
	ByUser        [][]int
}

// Username devolve o nome fixo do usuário i.
func Username(prefix string, index int) string {
	return fmt.Sprintf("%s_u%03d", prefix, index)
}

// GroupName devolve o nome fixo do grupo i.
func GroupName(prefix string, index int) string {
	return fmt.Sprintf("%s_g%02d", prefix, index)
}

// Build valida a configuração e monta o plano.
func Build(configuration Config) (Plan, error) {
	if configuration.Users < 2 {
		return Plan{}, errors.New("são necessários pelo menos 2 usuários")
	}
	// Com 2*DirectPerUser >= Users, os pares (i, i+k) do anel começam a se repetir.
	if configuration.DirectPerUser < 0 || 2*configuration.DirectPerUser >= configuration.Users {
		return Plan{}, fmt.Errorf("direct-per-user deve ficar entre 0 e %d", (configuration.Users-1)/2)
	}
	for _, size := range configuration.GroupSizes {
		if size < 3 || size > configuration.Users {
			return Plan{}, fmt.Errorf("tamanho de grupo %d fora do intervalo 3..%d", size, configuration.Users)
		}
	}
	if !usernamePattern.MatchString(Username(configuration.Prefix, configuration.Users-1)) {
		return Plan{}, fmt.Errorf("prefixo %q gera usernames inválidos (use [a-z0-9_], até 32 caracteres no total)", configuration.Prefix)
	}

	plan := Plan{
		Usernames: make([]string, configuration.Users),
		ByUser:    make([][]int, configuration.Users),
	}
	for index := range plan.Usernames {
		plan.Usernames[index] = Username(configuration.Prefix, index)
	}
	addConversation := func(conversation Conversation) {
		conversationIndex := len(plan.Conversations)
		plan.Conversations = append(plan.Conversations, conversation)
		for _, memberIndex := range conversation.Members {
			plan.ByUser[memberIndex] = append(plan.ByUser[memberIndex], conversationIndex)
		}
	}

	for index := 0; index < configuration.Users; index++ {
		for directIndex := 1; directIndex <= configuration.DirectPerUser; directIndex++ {
			addConversation(Conversation{Kind: KindDirect, Members: []int{index, (index + directIndex) % configuration.Users}})
		}
	}

	random := rand.New(rand.NewSource(configuration.Seed))
	for groupIndex, size := range configuration.GroupSizes {
		members := random.Perm(configuration.Users)[:size]
		addConversation(Conversation{Kind: KindGroup, Name: GroupName(configuration.Prefix, groupIndex), Members: members})
	}
	return plan, nil
}
