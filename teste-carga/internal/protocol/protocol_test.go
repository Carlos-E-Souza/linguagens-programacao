package protocol

import (
	"encoding/json"
	"testing"
	"time"
)

// Os frames abaixo reproduzem literalmente o formato enviado pelo servidor
// (back-end/internal/ws). Se o protocolo mudar, este teste deve quebrar.
func TestDecodeServerFrames(test *testing.T) {
	ack := `{"type":"message.ack","data":{"client_id":"c1","id":7,"conversation_id":3,"sequence":12,"created_at":"2026-11-25T10:00:00Z"}}`
	var envelope Envelope
	if failure := json.Unmarshal([]byte(ack), &envelope); failure != nil {
		test.Fatalf("decodificar envelope: %v", failure)
	}
	if envelope.Type != TypeMessageAck {
		test.Fatalf("tipo = %q, esperado %q", envelope.Type, TypeMessageAck)
	}
	var decodedAck AckPayload
	if failure := json.Unmarshal(envelope.Data, &decodedAck); failure != nil {
		test.Fatalf("decodificar ack: %v", failure)
	}
	if decodedAck.ClientID != "c1" || decodedAck.ID != 7 || decodedAck.ConversationID != 3 || decodedAck.Sequence != 12 {
		test.Fatalf("ack inesperado: %+v", decodedAck)
	}

	newMessage := `{"type":"message.new","data":{"id":7,"conversation_id":3,"sequence":12,"sender_id":5,"client_id":"c1","body":"x","created_at":"2026-11-25T10:00:00Z"}}`
	if failure := json.Unmarshal([]byte(newMessage), &envelope); failure != nil {
		test.Fatalf("decodificar envelope: %v", failure)
	}
	if envelope.Type != TypeMessageNew {
		test.Fatalf("tipo = %q, esperado %q", envelope.Type, TypeMessageNew)
	}
	var message Message
	if failure := json.Unmarshal(envelope.Data, &message); failure != nil {
		test.Fatalf("decodificar mensagem: %v", failure)
	}
	want := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	if message.SenderID != 5 || message.ClientID != "c1" || message.Sequence != 12 || message.Body != "x" || !message.CreatedAt.Equal(want) {
		test.Fatalf("mensagem inesperada: %+v", message)
	}

	errorFrame := `{"type":"error","data":{"code":"not_member","message":"x","client_id":"c9"}}`
	if failure := json.Unmarshal([]byte(errorFrame), &envelope); failure != nil {
		test.Fatalf("decodificar envelope: %v", failure)
	}
	var errorPayload ErrorPayload
	if failure := json.Unmarshal(envelope.Data, &errorPayload); failure != nil || errorPayload.Code != "not_member" || errorPayload.ClientID != "c9" {
		test.Fatalf("erro inesperado: %+v (%v)", errorPayload, failure)
	}

	status := `{"type":"message.status","data":{"conversation_id":3,"user_id":4,"up_to_sequence":12,"status":"read"}}`
	if failure := json.Unmarshal([]byte(status), &envelope); failure != nil {
		test.Fatalf("decodificar envelope: %v", failure)
	}
	var decodedStatus StatusPayload
	if failure := json.Unmarshal(envelope.Data, &decodedStatus); failure != nil || decodedStatus.Status != "read" || decodedStatus.UpToSequence != 12 || decodedStatus.UserID != 4 {
		test.Fatalf("status inesperado: %+v (%v)", decodedStatus, failure)
	}
}

func TestEncodeSend(test *testing.T) {
	envelope, failure := NewEnvelope(TypeMessageSend, SendPayload{ClientID: "c1", ConversationID: 3, Body: "oi"})
	if failure != nil {
		test.Fatalf("NewEnvelope: %v", failure)
	}
	got, failure := json.Marshal(envelope)
	if failure != nil {
		test.Fatalf("Marshal: %v", failure)
	}
	want := `{"type":"message.send","data":{"client_id":"c1","conversation_id":3,"body":"oi"}}`
	if string(got) != want {
		test.Fatalf("frame = %s\nesperado %s", got, want)
	}
}

func TestEncodeReceipt(test *testing.T) {
	envelope, failure := NewEnvelope(TypeMessageRead, ReceiptPayload{ConversationID: 3, UpToSequence: 12})
	if failure != nil {
		test.Fatalf("NewEnvelope: %v", failure)
	}
	got, _ := json.Marshal(envelope)
	want := `{"type":"message.read","data":{"conversation_id":3,"up_to_sequence":12}}`
	if string(got) != want {
		test.Fatalf("frame = %s\nesperado %s", got, want)
	}
}
