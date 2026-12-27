package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/many-mouth/many-mouth/internal/core/model"
	"github.com/many-mouth/many-mouth/internal/core/protocol"
)

func (g *Gateway) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	g.metrics.RequestsTotal.Add(1)
	g.metrics.ChatRequests.Add(1)
	if r.Method != http.MethodPost {
		g.metrics.ErrorsTotal.Add(1)
		g.writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed"))
		return
	}
	auth, apiErr := g.authorize(r)
	if apiErr != nil {
		g.metrics.ErrorsTotal.Add(1)
		g.writeError(w, r, apiErr)
		return
	}
	defer auth.ReleaseQuota()
	if !auth.allows("chat") {
		g.metrics.ErrorsTotal.Add(1)
		g.writeError(w, r, model.NewAPIError(http.StatusForbidden, "scope_denied", "api key scope denied"))
		return
	}
	var maxBytes int64
	if g.cfg != nil {
		maxBytes = g.cfg.MaxRequestBytes
	}
	req, err := protocol.ParseAnthropicMessagesRequest(r, maxBytes)
	if err != nil {
		g.metrics.ErrorsTotal.Add(1)
		g.writeError(w, r, toAPIError(err, http.StatusBadRequest))
		return
	}
	if req == nil {
		g.metrics.ErrorsTotal.Add(1)
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request", "invalid request body"))
		return
	}
	g.prepareAndServe(w, r, req, auth, chatOptions{
		endpoint: "/v1/messages", maxTokens: req.MaxTokens, apiKeyID: auth.KeyID,
	})
}

func (g *Gateway) handleAnthropicCountTokens(w http.ResponseWriter, r *http.Request) {
	g.metrics.RequestsTotal.Add(1)
	if r.Method != http.MethodPost {
		g.writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed"))
		return
	}
	auth, apiErr := g.authorize(r)
	if apiErr != nil {
		g.writeError(w, r, apiErr)
		return
	}
	defer auth.ReleaseQuota()
	var maxBytes int64
	if g.cfg != nil {
		maxBytes = g.cfg.MaxRequestBytes
	}
	var reader io.Reader = r.Body
	if maxBytes > 0 {
		reader = io.LimitReader(r.Body, maxBytes+1)
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_json", "invalid JSON body"))
		return
	}
	if maxBytes > 0 && int64(len(raw)) > maxBytes {
		g.writeError(w, r, model.NewAPIError(http.StatusRequestEntityTooLarge, "request_too_large", "request body too large"))
		return
	}
	var body map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil || body == nil {
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_json", "invalid JSON body"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"input_tokens": protocol.EstimateAnthropicTokens(body)})
}

func (g *Gateway) handleResponses(w http.ResponseWriter, r *http.Request) {
	g.metrics.RequestsTotal.Add(1)
	g.metrics.ChatRequests.Add(1)
	if r.Method != http.MethodPost {
		g.metrics.ErrorsTotal.Add(1)
		g.writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed"))
		return
	}
	auth, apiErr := g.authorize(r)
	if apiErr != nil {
		g.metrics.ErrorsTotal.Add(1)
		g.writeError(w, r, apiErr)
		return
	}
	defer auth.ReleaseQuota()
	if !auth.allows("chat") {
		g.metrics.ErrorsTotal.Add(1)
		g.writeError(w, r, model.NewAPIError(http.StatusForbidden, "scope_denied", "api key scope denied"))
		return
	}
	var maxBytes int64
	if g.cfg != nil {
		maxBytes = g.cfg.MaxRequestBytes
	}
	req, err := protocol.ParseResponsesRequest(r, maxBytes)
	if err != nil {
		g.metrics.ErrorsTotal.Add(1)
		g.writeError(w, r, toAPIError(err, http.StatusBadRequest))
		return
	}
	if req == nil {
		g.metrics.ErrorsTotal.Add(1)
		g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request", "invalid request body"))
		return
	}
	bodyMap := parseRawExtras(req.RawBody)
	previousID := strings.TrimSpace(asString(req.Metadata["previous_response_id"]))
	if previousID == "" {
		previousID = extraString(bodyMap, "previous_response_id")
	}
	store := true
	if v, ok := bodyMap["store"].(bool); ok && !v {
		store = false
	}
	var parallel *bool
	if v, ok := bodyMap["parallel_tool_calls"].(bool); ok {
		cp := v
		parallel = &cp
	}
	opts := chatOptions{
		endpoint: "/v1/responses", maxTokens: req.MaxTokens, apiKeyID: auth.KeyID,
		storeResponses: store, parallelToolCalls: parallel,
		customTools: responsesCustomTools(req.RawBody),
	}
	opts.deltaMessages = req.Messages
	if previousID != "" {
		namespace := auth.KeyID
		if namespace == "" {
			namespace = auth.KeyName
		}
		history := g.loadResponseHistory(r.Context(), previousID, namespace)
		if len(history) == 0 {
			g.metrics.ErrorsTotal.Add(1)
			g.writeError(w, r, model.NewAPIError(http.StatusBadRequest, "invalid_request",
				"previous response '"+previousID+"' not found"))
			return
		}
		merged := mergeResponseHistory(history, req.Messages)
		req.Messages = merged
		opts.deltaMessages = merged[len(history):]
		opts.previousResponseID = previousID
	}
	g.prepareAndServe(w, r, req, auth, opts)
}

func (g *Gateway) handleResponsesRetrieve(w http.ResponseWriter, r *http.Request) {
	g.metrics.RequestsTotal.Add(1)
	if r.Method != http.MethodGet {
		g.writeError(w, r, model.NewAPIError(http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed"))
		return
	}
	auth, apiErr := g.authorize(r)
	if apiErr != nil {
		g.writeError(w, r, apiErr)
		return
	}
	defer auth.ReleaseQuota()
	responseID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/responses/"), "/")
	if responseID == "" {
		g.writeError(w, r, model.NewAPIError(http.StatusNotFound, "not_found", "response not found"))
		return
	}
	namespace := auth.KeyID
	if namespace == "" {
		namespace = auth.KeyName
	}
	stored := g.responseByID(r.Context(), responseID, namespace)
	if stored == nil {
		g.writeError(w, r, model.NewAPIError(http.StatusNotFound, "not_found", "response '"+responseID+"' not found"))
		return
	}
	writeJSON(w, http.StatusOK, stored)
}
