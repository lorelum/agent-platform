package httpapi

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func TestSandboxDiscovery(t *testing.T) {
	srv, a, b, _ := newSandboxHTTPServer(t)
	h := srv.Handler()
	create := func(token, key, value string) sandbox.SandboxView {
		t.Helper()
		body := fmt.Sprintf(`{"template":"ubuntu-node-offline","labels":{"a.b":"x:y","batch":%q}}`, value)
		r := doSandboxReq(t, h, "POST", "/v1/sandboxes", token, key, body)
		var v sandbox.SandboxView
		if r.Code != 202 || json.Unmarshal(r.Body.Bytes(), &v) != nil {
			t.Fatal(r.Body.String())
		}
		return v
	}
	create(b, "other", "")
	for _, key := range []string{"skip", "old"} {
		value := ""
		if key == "skip" {
			value = "not-empty"
		}
		v := create(a, key, value)
		doSandboxReq(t, h, "DELETE", "/v1/sandboxes/"+v.ID, a, "", "")
	}
	one, two := create(a, "first", ""), create(a, "second", "")
	if one.CreatedAt == two.CreatedAt && one.ID > two.ID {
		one, two = two, one
	}
	get := func(path string, code int) []byte {
		t.Helper()
		r := doSandboxReq(t, h, "GET", path, a, "", "")
		if r.Code != code {
			t.Fatalf("%s: %d %s", path, r.Code, r.Body.String())
		}
		return r.Body.Bytes()
	}
	const filters = "/v1/sandboxes?label=a.b%3Ax%3Ay&label=batch:"
	var page sandbox.SandboxPage
	if err := json.Unmarshal(get("/v1/sandboxes?cursor=&state=&limit=", 200), &page); err != nil || len(page.Items) != 4 || page.NextCursor != nil {
		t.Fatalf("empty pagination defaults: %+v %v", page, err)
	}
	if err := json.Unmarshal(get(filters, 200), &page); err != nil || len(page.Items) != 3 {
		t.Fatalf("AND filter: %+v %v", page, err)
	}
	const query = filters + "&state=queued&limit=1"
	if err := json.Unmarshal(get(query, 200), &page); err != nil || len(page.Items) != 1 || page.Items[0].ID != one.ID || page.NextCursor == nil {
		t.Fatalf("first: %+v %v", page, err)
	}
	if err := json.Unmarshal(get(query+"&cursor="+*page.NextCursor, 200), &page); err != nil || len(page.Items) != 1 || page.Items[0].ID != two.ID || page.NextCursor != nil {
		t.Fatalf("second: %+v %v", page, err)
	}
	for _, q := range []string{"label=a.b:x", "label=a:b", "label=batch:%27%20OR%201%3D1--"} {
		if err := json.Unmarshal(get("/v1/sandboxes?"+q, 200), &page); err != nil || len(page.Items) != 0 {
			t.Fatalf("non-exact match for %s: %+v", q, page)
		}
	}
	for _, q := range []string{"label=a", "label=a:1&label=a:2", "label=A:x", "label=a:%00", "label=a:%ff", "label=a:%zz", "label=a:" + strings.Repeat("x", 65), "label=a:&label=b:&label=c:&label=d:&label=e:&label=f:&label=g:&label=h:&label=i:", "state=ready&state=queued", "waitMs=1"} {
		get("/v1/sandboxes?"+q, 400)
	}
	execs := "/v1/sandboxes/" + one.ID + "/execs"
	var empty sandbox.ExecPage
	if err := json.Unmarshal(get(execs, 200), &empty); err != nil || empty.Items == nil || len(empty.Items) != 0 || empty.NextCursor != nil {
		t.Fatalf("empty history: %+v %v", empty, err)
	}
	for _, q := range []string{"limit=0", "limit=101", "limit=1&limit=2", "waitMs=0", "state=queued", "cursor=bad", "cursor=", "cursor=a&cursor=b", "label=a:b"} {
		get(execs+"?"+q, 400)
	}
}

func TestSandboxFileCannotCompleteCorruptResponse(t *testing.T) {
	const size = 65537
	data := strings.Repeat("a", size)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	for _, tc := range []struct {
		name, body, sum string
		size            int64
	}{
		{"digest", data, daemonv1.EmptyBytesSHA256, size},
		{"short", data[:size-1], digest, size},
		{"extra", data + "x", digest, size},
		{"empty digest", "", digest, 0},
		{"empty extra", "x", daemonv1.EmptyBytesSHA256, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				stream := &sandbox.FileStream{Size: tc.size, SHA256: tc.sum, Body: io.NopCloser(strings.NewReader(tc.body))}
				serveSandboxFile(w, r, stream, time.Now().Add(time.Minute), time.Second)
			}))
			defer ts.Close()
			resp, err := ts.Client().Get(ts.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			n, err := io.Copy(io.Discard, resp.Body)
			if tc.size == 0 {
				if resp.StatusCode != 503 {
					t.Fatalf("invalid empty stream: %s", resp.Status)
				}
			} else if resp.StatusCode != 200 || err == nil || n >= tc.size || n == 0 {
				t.Fatalf("expected truncated response: %s bytes=%d err=%v", resp.Status, n, err)
			}
		})
	}
}
