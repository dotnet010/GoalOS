package openai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestComplete_RawExchangeObserverSeesWireBodies(t *testing.T) {
	const responseBody = "{\"choices\":[{\"message\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n"
	server, captured := captureOneRequest(t, responseBody)
	client := NewClient(Config{BaseURL: server.URL, Model: "qwen3.8"})
	var got Exchange
	client.SetExchangeObserver(func(exchange Exchange) error {
		got = exchange
		return nil
	})
	if _, err := client.Complete(context.Background(), planRequest(t)); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	wire := <-captured
	if string(got.RequestBody) != string(wire.body) {
		t.Errorf("observer 请求体不是实际 wire body：%q / %q", got.RequestBody, wire.body)
	}
	if string(got.ResponseBody) != responseBody || got.StatusCode != http.StatusOK {
		t.Errorf("observer 响应事实不符：status=%d body=%q", got.StatusCode, got.ResponseBody)
	}
	if got.TransportError != "" {
		t.Errorf("成功交换不应带传输错误：%q", got.TransportError)
	}
}

func TestComplete_ExchangeObserverFailureIsFailClosed(t *testing.T) {
	server, _ := captureOneRequest(t, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	client := NewClient(Config{BaseURL: server.URL, Model: "qwen3.8"})
	sentinel := errors.New("evidence disk full")
	client.SetExchangeObserver(func(Exchange) error { return sentinel })
	response, err := client.Complete(context.Background(), planRequest(t))
	if !errors.Is(err, sentinel) || response != nil {
		t.Fatalf("原始证据写失败必须中止调用：response=%+v err=%v", response, err)
	}
}

func TestComplete_HTTPErrorBodyIsStillArchived(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	}))
	defer server.Close()
	client := NewClient(Config{BaseURL: server.URL, Model: "qwen3.8"})
	var got Exchange
	client.SetExchangeObserver(func(exchange Exchange) error {
		got = exchange
		return nil
	})
	if _, err := client.Complete(context.Background(), planRequest(t)); err == nil {
		t.Fatal("HTTP 429 必须返回错误")
	}
	if got.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(got.ResponseBody), "rate limited") {
		t.Fatalf("非 2xx 原始响应未交给证据记录器：%+v", got)
	}
}
