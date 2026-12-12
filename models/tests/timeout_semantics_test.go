package tests_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	core "github.com/oines/astral-core"
	models "github.com/oines/astral-core/models"
	"github.com/oines/astral-core/models/provider/anthropic"
	"github.com/oines/astral-core/models/provider/google"
)

type blockingTransport struct{}

func (blockingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestGoogleAndAnthropicDistinguishTimeoutFromCancel(t *testing.T) {
	streaming := true
	for _, kind := range []string{"google", "anthropic"} {
		t.Run(kind, func(t *testing.T) {
			cfg := models.Config{
				Model:      "test-model",
				Streaming:  &streaming,
				HTTPClient: &http.Client{Transport: blockingTransport{}},
			}
			var m core.Model
			var err error
			if kind == "google" {
				m, err = google.New(cfg)
			} else {
				m, err = anthropic.New(cfg)
			}
			if err != nil {
				t.Fatal(err)
			}
			req := core.Request{ModelID: "test-model", MaxOutputTokens: 128, Messages: []core.Message{core.User("hi")}}

			timeoutCtx, stopTimeout := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer stopTimeout()
			reply, err := m.Stream(timeoutCtx, req, nil)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("timeout err=%v want DeadlineExceeded", err)
			}
			if reply.Message.FinishReason != core.FinishError {
				t.Fatalf("timeout FinishReason=%q want %q", reply.Message.FinishReason, core.FinishError)
			}

			cancelCtx, cancel := context.WithCancel(context.Background())
			go func() {
				time.Sleep(15 * time.Millisecond)
				cancel()
			}()
			reply, err = m.Stream(cancelCtx, req, nil)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel err=%v want Canceled", err)
			}
			if reply.Message.FinishReason != core.FinishCancelled {
				t.Fatalf("cancel FinishReason=%q want %q", reply.Message.FinishReason, core.FinishCancelled)
			}
		})
	}
}
