package management

import (
	"encoding/base64"
	"encoding/json"
	"strings"

	"github.com/17-log/yue-workbench/protocol"
)

func pageCursorMessage(resource string, filter any, payload string) []byte {
	return []byte("YUE/" + resource + "/v1\x00" + protocol.SHA([]byte(j(filter))) + "\x00" + payload)
}

func (s *Server) pageCursor(resource string, filter, position any) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(j(position)))
	return payload + "." + base64.RawURLEncoding.EncodeToString(s.signURL(pageCursorMessage(resource, filter, payload)))
}

func (s *Server) readPageCursor(resource string, filter any, cursor string, dst any) error {
	if len(cursor) > 1024 {
		return invalid
	}
	payload, signature, found := strings.Cut(cursor, ".")
	sig, err := base64.RawURLEncoding.DecodeString(signature)
	if !found || err != nil || !s.verifyURL(pageCursorMessage(resource, filter, payload), sig) {
		return invalid
	}
	body, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil || json.Unmarshal(body, dst) != nil {
		return invalid
	}
	return nil
}
