package server_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/openvaultdb/openvaultdb-go/pkg/auth"
	"github.com/openvaultdb/openvaultdb-go/pkg/server"
)

type brokenJSONReader struct {
	raw string
	err error
}

func (r *brokenJSONReader) Read(p []byte) (int, error) {
	if r.raw == "" {
		return 0, r.err
	}
	n := copy(p, r.raw)
	r.raw = r.raw[n:]
	if r.raw == "" {
		return n, r.err
	}
	return n, nil
}

// Invalid JSON must fail before token creation or any store/provider access.
func TestTokenCreatePreservesWrappedReaderError(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	s := server.New("synthetic-reader-test", nil, server.WithAuth(&auth.Config{OwnerToken: "synthetic-owner"}))
	t.Cleanup(s.CloseSnapshots)
	for _, raw := range []string{`{"label":"partial`, `{"label":`} {
		readErr := fmt.Errorf("synthetic wrapped: %w", io.ErrUnexpectedEOF)
		var old any
		wantErr := json.NewDecoder(&brokenJSONReader{raw, readErr}).Decode(&old)
		if wantErr != readErr {
			t.Fatalf("standard reader error identity changed: %T:%v", wantErr, wantErr)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/tokens", io.NopCloser(&brokenJSONReader{raw, readErr}))
		req.Header.Set("Authorization", "Bearer synthetic-owner")
		response := httptest.NewRecorder()
		s.Handler().ServeHTTP(response, req)
		var body struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusBadRequest || body.Error.Code != "bad_request" || body.Error.Message != "invalid JSON body: "+wantErr.Error() {
			t.Fatalf("public response changed: status=%d body=%s", response.Code, response.Body.String())
		}
	}
}
