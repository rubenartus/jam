package hub

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The dashboard calls join on these lists. One null stopped the whole page.
func TestViewHasNoNullLists(t *testing.T) {
	h, err := New(filepath.Join(t.TempDir(), "hub.json"), t.TempDir(), "aaaaaaaaaaaa", "tom")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	b := fmt.Sprintf(`{"v":1,"id":"bbbbbbbbbbbb","human":"ben","sent":%d,"agents":[{"name":"ben-1","working":true}],
"claims":[{"id":"k1","agent":"ben-1","expires":%d}],"messages":[{"id":"m1-ben","from":"ben-1","text":"x","at":%d}],
"decisions":[{"id":"d1-ben","by":"ben-1","question":"red?","at":%d}]}`, now, now+600000, now, now)
	h.Receive(map[string]string{"bbbbbbbbbbbb": "1"}, map[string][]byte{"bbbbbbbbbbbb": []byte(b)})
	out, _ := json.Marshal(h.View())
	for _, want := range []string{`"areas":[]`, `"to":[]`, `"humans":[]`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("no %s in %s", want, out)
		}
	}
}
