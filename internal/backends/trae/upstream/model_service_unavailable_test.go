package upstream

import (
	"context"
	"errors"
	"testing"
)

func TestModelServiceUnavailableIsTransient(t *testing.T) {
	message := "model service is unavailable\nerror, status code: 500, message: The service encountered an unexpected internal error."
	if !IsModelServiceUnavailable("3003", message) {
		t.Fatal("code 3003 must be recognized as model service unavailable")
	}
	if nativeModelUnsupportedText("model service is unavailable") {
		t.Fatal("model service unavailable must not be cached as deterministic model unsupported")
	}
	if got := classifyUpstreamError("3003", message); got != 503 {
		t.Fatalf("classifyUpstreamError(3003) = %d, want 503", got)
	}
}

func TestNativeAdaptModelServiceUnavailableNoFallback(t *testing.T) {
	in := make(chan NativeSSEEvent, 1)
	in <- NativeSSEEvent{Event: "error", Data: map[string]any{
		"code":    "3003",
		"message": "model service is unavailable\nerror, status code: 500, message: The service encountered an unexpected internal error.",
	}}
	close(in)
	var out map[string]any
	for item := range NativeAdapt(context.Background(), in, &NativeTurn{}, map[string]string{}, NativeAdaptOptions{}) {
		out = item
	}
	if out == nil || out["event"] != "error" {
		t.Fatalf("adapted event = %#v, want error", out)
	}
	data, _ := out["data"].(map[string]any)
	if data["fallback"] == true {
		t.Fatalf("3003 must not fallback to text bridge: %#v", data)
	}
	if data["status"] != 503 || data["account_fault"] != false || data["code"] != "3003" {
		t.Fatalf("adapted error data = %#v, want status 503 code 3003 account_fault false", data)
	}
}

func TestV5RaiseErrorModelServiceUnavailableNoFallback(t *testing.T) {
	err := V5RaiseError(map[string]any{
		"code":    "3003",
		"message": "model service is unavailable\nerror, status code: 500, message: The service encountered an unexpected internal error.",
	})
	var ue *UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("error = %T %v, want *UpstreamError", err, err)
	}
	if ue.Status != 503 || ue.AccountFault || ue.Code != "3003" {
		t.Fatalf("upstream error = %+v, want status 503 code 3003 account_fault false", ue)
	}
}
