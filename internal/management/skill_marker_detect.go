package management

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"

	"github.com/17-log/yue-workbench/internal/skillpack"
)

func detectSkillMarker(tenant, member string, body []byte) (slug, version, key string) {
	if !bytes.Contains(body, []byte("yue:skill=")) {
		return "", "", ""
	}
	matches := skillpack.FindSkillMarkers(body)
	if len(matches) == 0 {
		return "", "", ""
	}
	// The last marker selects the skill. Its first occurrence keeps re-quotes stable.
	last := matches[len(matches)-1]
	slug, version = string(body[last[2]:last[3]]), string(body[last[4]:last[5]])
	first := last[0]
	for _, m := range matches[:len(matches)-1] {
		if string(body[m[2]:m[3]]) == slug && string(body[m[4]:m[5]]) == version {
			first = m[0]
			break
		}
	}
	h := sha256.New()
	io.WriteString(h, tenant+"|"+member+"|"+slug+"|"+version+"|")
	h.Write(body[:first])
	return slug, version, hex.EncodeToString(h.Sum(nil)[:16])
}
