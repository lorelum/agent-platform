package github

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResidentReleaseNumericLatestAndUnavailableEvidence(t *testing.T) {
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	f, err := z.Create("resident-candidate.json")
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write([]byte(`{"base":{"repository":"ghcr.io/lorelum/agent-platform/resident-worker","tag":"baseline-v2.10"},"agents":{"codex":{"repository":"ghcr.io/lorelum/agent-platform/codex-assets","tag":"baseline-v2.10"},"omp":{"repository":"ghcr.io/lorelum/agent-platform/omp-assets","tag":"baseline-v2.10"}},"ghVersion":"2.97.0"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(archive.Bytes())
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprint("expired=", expired), func(t *testing.T) {
			tagListings := 0
			lookups := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/archive" {
					if r.Header.Get("Authorization") != "" {
						t.Error("credential forwarded to signed download endpoint")
						w.WriteHeader(401)
						return
					}
					_, _ = w.Write(archive.Bytes())
					return
				}
				if r.Header.Get("Authorization") != "Bearer synthetic-release-read" {
					w.WriteHeader(401)
					return
				}
				switch {
				case strings.HasSuffix(r.URL.Path, "/tags"):
					tagListings++
					_, _ = fmt.Fprint(w, `[{"name":"baseline-v2.9"},{"name":"baseline-v2.1"},{"name":"baseline-v2.10"},{"name":"baseline-v2.11"}]`)
				case strings.HasSuffix(r.URL.Path, "/ci.yml/runs"):
					tag := r.URL.Query().Get("branch")
					lookups++
					if tag == "baseline-v2.11" {
						_, _ = fmt.Fprint(w, `{"total_count":0,"workflow_runs":[]}`)
						return
					}
					if tag != "baseline-v2.10" {
						t.Error("fell back to an older tag or sorted lexically", tag)
					}
					_, _ = fmt.Fprintf(w, `{"total_count":1,"workflow_runs":[{"id":10,"head_branch":%q,"head_sha":"commit","event":"push","conclusion":"success","path":".github/workflows/ci.yml"}]}`, tag)
				case strings.HasSuffix(r.URL.Path, "/jobs"):
					_, _ = fmt.Fprint(w, `{"total_count":1,"jobs":[{"name":"retag release from sha digest (no build)","conclusion":"success"}]}`)
				case strings.HasSuffix(r.URL.Path, "/artifacts"):
					_, _ = fmt.Fprintf(w, `{"total_count":1,"artifacts":[{"id":3,"name":"resident-candidate-baseline-v2.10","expired":%t,"digest":"sha256:%s","workflow_run":{"id":10,"head_sha":"commit","head_branch":"baseline-v2.10"}}]}`, expired, hex.EncodeToString(digest[:]))
				case strings.HasSuffix(r.URL.Path, "/3/zip"):
					w.Header().Set("Location", "https://download.example/archive?signature=sensitive")
					w.WriteHeader(302)
				default:
					t.Error("unexpected source request", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			path := filepath.Join(t.TempDir(), "credential")
			if err := os.WriteFile(path, []byte("synthetic-release-read\n"), 0600); err != nil {
				t.Fatal(err)
			}
			source, err := NewResidentReleases(path)
			if err != nil {
				t.Fatal(err)
			}
			source.client.Transport = accountTransport{server.URL, server.Client().Transport}
			release, err := source.Resolve(context.Background(), "")
			if expired {
				if err == nil {
					t.Fatal("expired highest successful evidence became an update or no-update result")
				}
			} else if err != nil || release.Tag != "baseline-v2.10" || release.Combination.MCPVersion != "" {
				t.Fatal("wrong numeric target or fabricated historical capability", release, err)
			}
			explicit, explicitErr := source.Resolve(context.Background(), "baseline-v2.10")
			if expired {
				if explicitErr == nil {
					t.Fatal("explicit version bypassed expired evidence")
				}
			} else if explicitErr != nil || explicit.Tag != "baseline-v2.10" {
				t.Fatal("explicit version was not resolved exactly", explicit, explicitErr)
			}
			if _, err := source.Resolve(context.Background(), "baseline-v2.11"); err == nil {
				t.Fatal("unpublished explicit version fell back to a successful release")
			}
			before := lookups
			if _, err := source.Resolve(context.Background(), "../baseline-v2.10"); err == nil {
				t.Fatal("invalid explicit tag was accepted")
			}
			if tagListings != 1 || lookups != before {
				t.Fatal("explicit version enumerated unrelated tags or invalid input reached GitHub")
			}
		})
	}
}

func TestResidentReleaseIncompleteTagEnumerationFails(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/tags") {
			t.Error("searched runs from an incomplete tag listing")
		}
		_, _ = fmt.Fprint(w, "["+strings.TrimSuffix(strings.Repeat(`{"name":"baseline-v2.10"},`, 100), ",")+"]")
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(path, []byte("synthetic-read"), 0600); err != nil {
		t.Fatal(err)
	}
	source, err := NewResidentReleases(path)
	if err != nil {
		t.Fatal(err)
	}
	source.client.Transport = accountTransport{server.URL, server.Client().Transport}
	if _, err := source.Resolve(context.Background(), ""); err == nil {
		t.Fatal("partial tag enumeration claimed latest")
	}
}
