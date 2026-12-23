package testutil

import (
	"fmt"
	"io"
	"net/http"
)

// AnswerStatusText answers every request with HTTP 503 and text as its status text, which net/http's own server writes
// itself.
func AnswerStatusText(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			panic(err)
		}
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 503 %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", text)
		_ = conn.Close()
	}
}
