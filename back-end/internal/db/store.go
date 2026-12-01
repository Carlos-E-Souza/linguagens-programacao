package db

import (
	"context"
	"database/sql"
	"strings"
)

// Store expõe todas as operações de banco do servidor.
//
// É um invólucro fino sobre *sql.DB em vez de um conjunto de funções
// soltas, para que os handlers dependam de um único valor. Não guarda
// estado mutável, então uma única instância pode ser compartilhada entre
// os handlers REST, o hub e os workers de persistência.
type Store struct {
	database *sql.DB
}

// NewStore envolve uma conexão de banco já aberta.
func NewStore(handle *sql.DB) *Store {
	return &Store{database: handle}
}

// Database devolve a conexão subjacente, para os poucos chamadores que precisam
// rodar a própria transação envolvendo vários repositórios.
func (store *Store) Database() *sql.DB {
	return store.database
}

// isUniqueViolation informa se failure é uma falha de restrição UNIQUE.
//
// modernc.org/sqlite não exporta um erro tipado para isso, então a
// checagem é pela mensagem. Ela fica restrita a esta função para que uma
// troca de driver só precise de ajuste aqui.
func isUniqueViolation(failure error) bool {
	if failure == nil {
		return false
	}
	return strings.Contains(strings.ToUpper(failure.Error()), "UNIQUE CONSTRAINT FAILED")
}

// isForeignKeyViolation informa se failure é uma falha de FOREIGN KEY.
func isForeignKeyViolation(failure error) bool {
	if failure == nil {
		return false
	}
	return strings.Contains(strings.ToUpper(failure.Error()), "FOREIGN KEY CONSTRAINT FAILED")
}

// transactionFunc é o corpo de uma transação. Devolver erro desfaz; devolver nil
// confirma.
type transactionFunc func(transaction *sql.Tx) error

// withTransaction roda fn dentro de uma transação, confirmando em caso de sucesso e
// desfazendo em caso de erro ou panic.
//
// O rollback é adiado (defer) incondicionalmente porque Rollback depois de
// um Commit bem-sucedido devolve sql.ErrTxDone e não faz nada, então o
// caminho de sucesso não é afetado.
func (store *Store) withTransaction(requestContext context.Context, operation transactionFunc) error {
	transaction, failure := store.database.BeginTx(requestContext, nil)
	if failure != nil {
		return failure
	}
	defer transaction.Rollback()

	if failure := operation(transaction); failure != nil {
		return failure
	}

	return transaction.Commit()
}
