package executor

import (
	"net/http"
	"strings"
	"testing"
)

func TestMistralEventErrorRateLimit(t *testing.T) {
	line := []byte(`15:{"message":"Message rate limit reached","category":"rate_limit","httpCode":429}`)
	err := mistralEventError(line)
	if err == nil {
		t.Fatal("expected embedded upstream error, got nil")
	}
	if got := err.StatusCode(); got != http.StatusTooManyRequests {
		t.Fatalf("status=%d want %d", got, http.StatusTooManyRequests)
	}
	if !strings.Contains(err.Error(), "Message rate limit reached") {
		t.Fatalf("error=%q missing upstream message", err)
	}
}

func TestMistralEventErrorWrapped(t *testing.T) {
	line := []byte(`15:{"json":{"message":"conversation rejected","category":"validation_error","httpCode":400}}`)
	err := mistralEventError(line)
	if err == nil {
		t.Fatal("expected wrapped upstream error, got nil")
	}
	if got := err.StatusCode(); got != http.StatusBadRequest {
		t.Fatalf("status=%d want %d", got, http.StatusBadRequest)
	}
}

func TestMistralEventErrorIgnoresNormalMessage(t *testing.T) {
	line := []byte(`15:{"json":{"type":"message","patches":[{"op":"replace","path":"/generationStatus","value":"success"}]}}`)
	if err := mistralEventError(line); err != nil {
		t.Fatalf("normal event returned error: %v", err)
	}
}

func TestOpenAIResponseHasContentRejectsEmptyCompletion(t *testing.T) {
	body := []byte(`{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`)
	if openAIResponseHasContent(body) {
		t.Fatal("empty completion must not be accepted as a successful upstream response")
	}
}

func TestOpenAIResponseHasContentAcceptsText(t *testing.T) {
	body := []byte(`{"choices":[{"message":{"role":"assistant","content":"青竹-7391"},"finish_reason":"stop"}]}`)
	if !openAIResponseHasContent(body) {
		t.Fatal("text completion should be accepted")
	}
}
