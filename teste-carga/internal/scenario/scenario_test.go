package scenario

import (
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var defaultConfig = Config{Prefix: "carga", Users: 100, DirectPerUser: 3, GroupSizes: []int{5, 5, 10, 10, 20, 50}, Seed: 1}

func TestBuildDefault(test *testing.T) {
	plan, failure := Build(defaultConfig)
	if failure != nil {
		test.Fatalf("Build: %v", failure)
	}
	if len(plan.Conversations) != 306 {
		test.Fatalf("conversas = %d, esperado 306", len(plan.Conversations))
	}
	if plan.Usernames[0] != "carga_u000" || plan.Usernames[99] != "carga_u099" {
		test.Fatalf("usernames inesperados: %q, %q", plan.Usernames[0], plan.Usernames[99])
	}

	pairs := map[[2]int]bool{}
	var groupSizes []int
	groupIndex := 0
	for _, conversation := range plan.Conversations {
		switch conversation.Kind {
		case "direct":
			if len(conversation.Members) != 2 || conversation.Members[0] == conversation.Members[1] {
				test.Fatalf("direta inválida: %v", conversation.Members)
			}
			firstMember, secondMember := conversation.Members[0], conversation.Members[1]
			if firstMember > secondMember {
				firstMember, secondMember = secondMember, firstMember
			}
			if pairs[[2]int{firstMember, secondMember}] {
				test.Fatalf("par repetido: %d-%d", firstMember, secondMember)
			}
			pairs[[2]int{firstMember, secondMember}] = true
			if conversation.Name != "" {
				test.Fatalf("direta com nome %q", conversation.Name)
			}
		case "group":
			seen := map[int]bool{}
			for _, memberIndex := range conversation.Members {
				if memberIndex < 0 || memberIndex >= 100 || seen[memberIndex] {
					test.Fatalf("membro inválido ou repetido %d em %v", memberIndex, conversation.Members)
				}
				seen[memberIndex] = true
			}
			if conversation.Name != GroupName("carga", groupIndex) {
				test.Fatalf("nome = %q, esperado %q", conversation.Name, GroupName("carga", groupIndex))
			}
			groupIndex++
			groupSizes = append(groupSizes, len(conversation.Members))
		default:
			test.Fatalf("tipo inesperado %q", conversation.Kind)
		}
	}
	if !reflect.DeepEqual(groupSizes, []int{5, 5, 10, 10, 20, 50}) {
		test.Fatalf("tamanhos dos grupos = %v", groupSizes)
	}

	for userIndex, conversations := range plan.ByUser {
		want := []int{}
		for index, conversation := range plan.Conversations {
			for _, memberIndex := range conversation.Members {
				if memberIndex == userIndex {
					want = append(want, index)
				}
			}
		}
		got := append([]int{}, conversations...)
		sort.Ints(got)
		if !reflect.DeepEqual(got, want) {
			test.Fatalf("ByUser[%d] = %v, esperado %v", userIndex, got, want)
		}
	}
}

func TestBuildDeterministic(test *testing.T) {
	firstPlan, _ := Build(defaultConfig)
	secondPlan, _ := Build(defaultConfig)
	if !reflect.DeepEqual(firstPlan, secondPlan) {
		test.Fatal("mesma semente gerou planos diferentes")
	}
	other := defaultConfig
	other.Seed = 2
	plan, _ := Build(other)
	if reflect.DeepEqual(firstPlan.Conversations, plan.Conversations) {
		test.Fatal("sementes diferentes geraram os mesmos grupos")
	}
}

func TestBuildRejectsInvalid(test *testing.T) {
	cases := map[string]func(*Config){
		"um usuário":          func(config *Config) { config.Users = 1 },
		"diretas demais":      func(config *Config) { config.DirectPerUser = 100 },
		"grupo pequeno":       func(config *Config) { config.GroupSizes = []int{2} },
		"grupo grande":        func(config *Config) { config.GroupSizes = []int{101} },
		"prefixo maiúsculo":   func(config *Config) { config.Prefix = "Carga" },
		"prefixo muito longo": func(config *Config) { config.Prefix = strings.Repeat("a", 30) },
	}
	for name, mutate := range cases {
		test.Run(name, func(test *testing.T) {
			configuration := defaultConfig
			configuration.GroupSizes = append([]int{}, defaultConfig.GroupSizes...)
			mutate(&configuration)
			if _, failure := Build(configuration); failure == nil {
				test.Fatal("esperava erro")
			}
		})
	}
}

func TestUsernameFormat(test *testing.T) {
	validUsername := regexp.MustCompile(`^[a-z0-9_]{3,32}$`)
	if got := Username("carga", 7); got != "carga_u007" || !validUsername.MatchString(got) {
		test.Fatalf("Username = %q", got)
	}
	if got := GroupName("carga", 3); got != "carga_g03" {
		test.Fatalf("GroupName = %q", got)
	}
}
