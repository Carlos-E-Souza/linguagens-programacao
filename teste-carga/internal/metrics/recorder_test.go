package metrics

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Carlos-E-Souza/linguagens-programacao/teste-carga/internal/protocol"
)

var startTime = time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)

func newTestMessage(clientID string, conversationID, sender, sequence int64) protocol.Message {
	return protocol.Message{ClientID: clientID, ConversationID: conversationID, SenderID: sender, Sequence: sequence}
}

func TestRecorderHappyPath(test *testing.T) {
	recorder := NewRecorder(startTime)
	recorder.Sent("c1", 1, "group", 1, []int64{2, 3}, startTime)
	recorder.Acked("c1", startTime.Add(5*time.Millisecond))
	recorder.Received(2, newTestMessage("c1", 1, 1, 1), startTime.Add(10*time.Millisecond))
	recorder.Received(3, newTestMessage("c1", 1, 1, 1), startTime.Add(20*time.Millisecond))

	summary := recorder.Finalize()
	if summary.Sent != 1 || summary.Acked != 1 || summary.Delivered != 2 || summary.ExpectedDeliveries != 2 || summary.MissingDeliveries != 0 || summary.MissingAcks != 0 {
		test.Fatalf("contagens inesperadas: %+v", summary)
	}
	if summary.Ack.P50 != 5*time.Millisecond {
		test.Fatalf("ACK p50 = %v", summary.Ack.P50)
	}
	if summary.DeliveryGroup.Max != 20*time.Millisecond || summary.DeliveryGroup.Count != 2 {
		test.Fatalf("entrega em grupo inesperada: %+v", summary.DeliveryGroup)
	}
	if summary.DeliveryDirect.Count != 0 {
		test.Fatalf("entrega direta inesperada: %+v", summary.DeliveryDirect)
	}
}

func TestRecorderSeparatesKinds(test *testing.T) {
	recorder := NewRecorder(startTime)
	recorder.Sent("d1", 5, "direct", 1, []int64{2}, startTime)
	recorder.Received(2, newTestMessage("d1", 5, 1, 1), startTime.Add(7*time.Millisecond))
	summary := recorder.Finalize()
	if summary.DeliveryDirect.Count != 1 || summary.DeliveryDirect.Max != 7*time.Millisecond || summary.DeliveryGroup.Count != 0 {
		test.Fatalf("separação por tipo falhou: direct=%+v group=%+v", summary.DeliveryDirect, summary.DeliveryGroup)
	}
}

func TestRecorderIgnoresSenderEcho(test *testing.T) {
	recorder := NewRecorder(startTime)
	recorder.Sent("c1", 1, "group", 1, []int64{2}, startTime)
	recorder.Received(1, newTestMessage("c1", 1, 1, 1), startTime.Add(time.Millisecond))
	recorder.Received(1, newTestMessage("c1", 1, 1, 1), startTime.Add(2*time.Millisecond))
	summary := recorder.Finalize()
	if summary.Delivered != 0 || summary.Duplicates != 0 || summary.OrderViolations != 0 {
		test.Fatalf("eco do remetente contado: %+v", summary)
	}
}

func TestRecorderIgnoresUnknownClientID(test *testing.T) {
	recorder := NewRecorder(startTime)
	recorder.Received(2, newTestMessage("de-outra-execucao", 1, 9, 1), startTime)
	recorder.Acked("de-outra-execucao", startTime)
	summary := recorder.Finalize()
	if summary.Delivered != 0 || summary.Acked != 0 || summary.Duplicates != 0 {
		test.Fatalf("client_id desconhecido contado: %+v", summary)
	}
}

func TestRecorderDuplicateAndOrder(test *testing.T) {
	recorder := NewRecorder(startTime)
	recorder.Sent("a", 1, "group", 1, []int64{2}, startTime)
	recorder.Sent("b", 1, "group", 1, []int64{2}, startTime)
	recorder.Received(2, newTestMessage("a", 1, 1, 5), startTime.Add(time.Millisecond))
	recorder.Received(2, newTestMessage("a", 1, 1, 5), startTime.Add(2*time.Millisecond))
	recorder.Received(2, newTestMessage("b", 1, 1, 4), startTime.Add(3*time.Millisecond))
	summary := recorder.Finalize()
	if summary.Duplicates != 1 {
		test.Fatalf("duplicatas = %d, esperado 1", summary.Duplicates)
	}
	if summary.OrderViolations != 1 {
		test.Fatalf("violações de ordem = %d, esperado 1", summary.OrderViolations)
	}
	if summary.Delivered != 2 {
		test.Fatalf("entregues = %d, esperado 2", summary.Delivered)
	}
}

func TestRecorderFinalizeCountsMissing(test *testing.T) {
	recorder := NewRecorder(startTime)
	recorder.Sent("c1", 1, "group", 1, []int64{2, 3}, startTime)
	recorder.Received(2, newTestMessage("c1", 1, 1, 1), startTime.Add(time.Millisecond))
	summary := recorder.Finalize()
	if summary.MissingAcks != 1 || summary.MissingDeliveries != 1 || summary.ExpectedDeliveries != 2 {
		test.Fatalf("faltantes inesperados: %+v", summary)
	}
}

func TestRecorderCounters(test *testing.T) {
	recorder := NewRecorder(startTime)
	recorder.Error("not_member")
	recorder.Error("not_member")
	recorder.Status("read")
	recorder.Disconnected(4)
	summary := recorder.Finalize()
	if summary.Errors["not_member"] != 2 || summary.Statuses["read"] != 1 || summary.Disconnects != 1 {
		test.Fatalf("contadores inesperados: %+v", summary)
	}
}

func TestRecorderTimeline(test *testing.T) {
	recorder := NewRecorder(startTime)
	recorder.Sent("a", 1, "direct", 1, []int64{2}, startTime.Add(500*time.Millisecond))
	recorder.Sent("b", 1, "direct", 1, []int64{2}, startTime.Add(1500*time.Millisecond))
	recorder.Acked("b", startTime.Add(1600*time.Millisecond))
	recorder.Received(2, newTestMessage("b", 1, 1, 1), startTime.Add(2100*time.Millisecond))
	summary := recorder.Finalize()
	if len(summary.Timeline) != 3 {
		test.Fatalf("timeline com %d baldes, esperado 3: %+v", len(summary.Timeline), summary.Timeline)
	}
	if summary.Timeline[0].Sent != 1 || summary.Timeline[1].Sent != 1 || summary.Timeline[1].Acked != 1 || summary.Timeline[2].Delivered != 1 {
		test.Fatalf("timeline inesperada: %+v", summary.Timeline)
	}
	for index, bucket := range summary.Timeline {
		if bucket.Second != index {
			test.Fatalf("balde %d com Second=%d", index, bucket.Second)
		}
	}
}

func TestRecorderConcurrent(test *testing.T) {
	recorder := NewRecorder(startTime)
	var waitGroup sync.WaitGroup
	for goroutineIndex := 0; goroutineIndex < 50; goroutineIndex++ {
		waitGroup.Add(1)
		go func(goroutineIndex int) {
			defer waitGroup.Done()
			for index := 0; index < 100; index++ {
				clientID := fmt.Sprintf("%d-%d", goroutineIndex, index)
				timestamp := startTime.Add(time.Duration(index) * time.Millisecond)
				recorder.Sent(clientID, int64(goroutineIndex), "direct", int64(goroutineIndex), []int64{1000}, timestamp)
				recorder.Acked(clientID, timestamp)
				recorder.Received(1000, newTestMessage(clientID, int64(goroutineIndex), int64(goroutineIndex), int64(index+1)), timestamp)
			}
		}(goroutineIndex)
	}
	waitGroup.Wait()
	summary := recorder.Finalize()
	if summary.Sent != 5000 || summary.Acked != 5000 || summary.Delivered != 5000 || summary.OrderViolations != 0 {
		test.Fatalf("contagens concorrentes inesperadas: %+v", summary)
	}
}
