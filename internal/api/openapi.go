package api

import (
	"encoding/json"
	"net/http"

	"github.com/cortexgo/cortexgo/internal/apperror"
)

// openAPIDocument is static, so it is encoded once instead of per request.
var openAPIDocument = func() []byte {
	doc, err := json.Marshal(map[string]any{
		"openapi": "3.0.3",
		"info":    map[string]string{"title": "CortexGo API", "version": "v1"},
		"paths": map[string]any{
			"/healthz":             map[string]any{"get": map[string]string{"summary": "Health check"}},
			"/v1/chat/completions": map[string]any{"post": map[string]string{"summary": "Chat completion"}},
			"/chat":                map[string]any{"post": map[string]string{"summary": "Chat"}},
		},
	})
	if err != nil {
		panic(err)
	}
	return append(doc, '\n')
}()

func (s *Server) openAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, r, apperror.New("method_not_allowed", "method not allowed", http.StatusMethodNotAllowed))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(openAPIDocument)
}
