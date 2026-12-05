package workerbridge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const desktopSkill = "paseo-advisor"
const unmanagedSkill = "user-skill"
const skillTestBytes = "exact upstream bytes\r\n"

func skillsTestBridge(t *testing.T) (*bridge, string, string) {
	t.Helper()
	volume := t.TempDir()
	destination := filepath.Join(volume, "skills")
	source := t.TempDir()
	putTestSkill(t, source, desktopSkill, skillTestBytes)
	putTestSkill(t, destination, unmanagedSkill, "user-managed")
	b := &bridge{ctx: context.Background(), uid: "pod-new"}
	b.openSkills = func() (*workerSkills, error) {
		root, err := os.Open(volume)
		if err != nil {
			return nil, err
		}
		store, err := newWorkerSkills(root, source)
		if err != nil {
			root.Close()
		}
		return store, err
	}
	return b, destination, source
}

func putTestSkill(t *testing.T, root, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, name), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, name, skillFile), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func expectSkillBytes(t *testing.T, root, name, content string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, name, skillFile))
	if err != nil || string(data) != content {
		t.Fatalf("%s bytes = %q, %v; want %q", name, data, err, content)
	}
}

func skillsTestRequest(t *testing.T, b *bridge, method, query, body string, code int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, skillsEndpoint+query, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	b.serve(w, r)
	if w.Code != code {
		t.Fatalf("%s %s status = %d; want %d; body: %s", method, query, w.Code, code, w.Body.String())
	}
	return w
}

func TestSkillsWireAndSelection(t *testing.T) {
	b, destination, source := skillsTestBridge(t)
	const status = `{"podUid":"pod-new","op":"status","selection":{"mode":"all"}}`
	const reconcile = `{"podUid":"pod-new","op":"reconcile","selection":{"mode":"all"}}`
	const deselected = `{"podUid":"pod-new","op":"reconcile","selection":{"mode":"custom","skills":[]}}`
	const save = `{"podUid":"pod-new","op":"save","selection":{"mode":"custom","skills":[]},"previousSelection":{"mode":"all"},"confirmedRemovals":` // completed per request
	post := func(body string, code int) *httptest.ResponseRecorder {
		return skillsTestRequest(t, b, http.MethodPost, "", body, code)
	}
	w := skillsTestRequest(t, b, http.MethodHead, "?podUid=pod-new", "", http.StatusNoContent)
	if w.Header().Get(skillsPodUIDHeader) != "pod-new" || w.Header().Get(skillsVersionHeader) != "1" || w.Body.Len() != 0 {
		t.Fatalf("unexpected HEAD reply: %v %q", w.Header(), w.Body)
	}
	skillsTestRequest(t, b, http.MethodHead, "?podUid=pod-old", "", http.StatusConflict)
	post(strings.Replace(reconcile, "pod-new", "pod-old", 1), http.StatusConflict)
	post(reconcile+strings.Repeat(" ", maxSkillsJSON), http.StatusRequestEntityTooLarge)
	var reply skillsReply
	w = post(status, http.StatusOK)
	if err := decodeControl(w.Body.Bytes(), &reply); err != nil || reply.PodUID != "pod-new" ||
		!reflect.DeepEqual(reply.Status, skillsStatus{
			State: "not-installed", Available: []string{desktopSkill}, Installed: []string{},
			Ops: []skillOperation{{Kind: "add", Name: desktopSkill}},
		}) {
		t.Fatalf("status payload = %s (%v)", w.Body, err)
	}
	if _, err := os.Lstat(filepath.Join(destination, desktopSkill)); !os.IsNotExist(err) {
		t.Fatalf("nonmutating requests or rejected reconcile installed a skill: %v", err)
	}
	post(reconcile, http.StatusOK)
	expectSkillBytes(t, destination, desktopSkill, skillTestBytes)
	putTestSkill(t, source, desktopSkill, "next upstream version\n")
	post(reconcile, http.StatusOK)
	expectSkillBytes(t, destination, desktopSkill, "next upstream version\n")
	post(deselected, http.StatusOK)
	expectSkillBytes(t, destination, desktopSkill, "next upstream version\n")

	var pending skillsSaveReply
	w = post(save+`[]}`, http.StatusOK)
	if err := decodeControl(w.Body.Bytes(), &pending); err != nil || pending.Status.State != "up-to-date" ||
		pending.Confirmation == nil || !reflect.DeepEqual(pending.Confirmation.Removals, []string{desktopSkill}) {
		t.Fatalf("save confirmation = %s (%v)", w.Body, err)
	}
	expectSkillBytes(t, destination, desktopSkill, "next upstream version\n")
	w = post(save+`["paseo-advisor"]}`, http.StatusOK)
	if err := decodeControl(w.Body.Bytes(), &pending); err != nil || pending.Status.State != "not-installed" ||
		len(pending.Status.Ops) != 0 || pending.Confirmation != nil {
		t.Fatalf("confirmed save = %s (%v)", w.Body, err)
	}
	if _, err := os.Lstat(filepath.Join(destination, desktopSkill)); !os.IsNotExist(err) {
		t.Fatalf("confirmed save kept skill: %v", err)
	}
	post(reconcile, http.StatusOK)
	w = post(`{"podUid":"pod-new","op":"uninstall","selection":{"mode":"all"}}`, http.StatusOK)
	if err := decodeControl(w.Body.Bytes(), &reply); err != nil || reply.Status.State != "not-installed" ||
		!reflect.DeepEqual(reply.Status.Ops, []skillOperation{{Kind: "add", Name: desktopSkill}}) {
		t.Fatalf("uninstall payload = %s (%v)", w.Body, err)
	}
	if _, err := os.Lstat(filepath.Join(destination, desktopSkill)); !os.IsNotExist(err) {
		t.Fatalf("uninstall kept a bridge-owned skill: %v", err)
	}
	expectSkillBytes(t, destination, unmanagedSkill, "user-managed")
}

func TestSkillsProtectedPaths(t *testing.T) {
	b, destination, _ := skillsTestBridge(t)
	const reconcile = `{"podUid":"pod-new","op":"reconcile","selection":{"mode":"all"}}`
	const uninstall = `{"podUid":"pod-new","op":"uninstall","selection":{"mode":"all"}}`
	post := func(body string, code int) {
		skillsTestRequest(t, b, http.MethodPost, "", body, code)
	}
	outside := t.TempDir()
	putTestSkill(t, outside, desktopSkill, "user-owned")
	target := filepath.Join(destination, desktopSkill)
	if err := os.Symlink(filepath.Join(outside, desktopSkill), target); err != nil {
		t.Fatal(err)
	}
	post(reconcile, http.StatusUnprocessableEntity)
	post(uninstall, http.StatusOK)
	expectSkillBytes(t, destination, desktopSkill, "user-owned")
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	putTestSkill(t, destination, desktopSkill, "AP replacement")
	post(reconcile, http.StatusUnprocessableEntity)
	post(uninstall, http.StatusOK)
	expectSkillBytes(t, destination, desktopSkill, "AP replacement")
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}
	post(reconcile, http.StatusOK)
	putTestSkill(t, destination, desktopSkill, "user edit to installed skill")
	post(reconcile, http.StatusUnprocessableEntity)
	post(uninstall, http.StatusUnprocessableEntity)
	expectSkillBytes(t, destination, desktopSkill, "user edit to installed skill")
	expectSkillBytes(t, outside, desktopSkill, "user-owned")
	expectSkillBytes(t, destination, unmanagedSkill, "user-managed")
}
