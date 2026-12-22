package k8s_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/httpapi"
	k8s "github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

type capacityRunTransport struct {
	uids map[string]string
}

func (t capacityRunTransport) ConversationCapabilities(_ context.Context, scope agentrun.Scope) (agentrun.RunCapabilities, error) {
	if t.uids[scope.WorkerID] != scope.PodUID {
		return agentrun.RunCapabilities{}, agentrun.ErrPodReplaced
	}
	return agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version}, nil
}

func (capacityRunTransport) Target(context.Context, agentrun.Job) (agentrun.Target, error) {
	return nil, agentrun.ErrUnavailable
}

// TestBridge30WorkerRealHTTPLongPollAndColdAdmissionCapacity exercises the full
// Control Plane HTTP stack under real client-go rate limiters:
//   - 30 Running Workers (10 v2 codex+omp with active SQLite conversations + 20 v2 codex)
//   - 10 concurrent real HTTP GET /events?after=N&waitMs=4000 long-poll sessions
//     with verified pre-park + post-park credential/Pod rechecks (historyVerify delta == 2),
//     committed SQLite events, event-driven wakeups, and cursor advancement
//   - continuous cross-Worker HTTP POST /internal/paseo/v1/remote-admit calls
//   - 2 consecutive ReconcileOnce cycles directly observing per-Worker Reconcile and
//     SyncBridgeTarget completion (cannot be spoofed by foreground Admit probes)
func TestBridge30WorkerRealHTTPLongPollAndColdAdmissionCapacity(t *testing.T) {
	const (
		workerCount      = 30
		longPollSessions = 10
	)
	f := k8s.NewBridgeCapacityFixture(t, workerCount, longPollSessions)
	ctx := context.Background()
	store := f.Store()
	owner := f.Owner()
	admission := f.Admission()

	uids := make(map[string]string, workerCount)
	for i := range workerCount {
		uids[fmt.Sprintf("ctr-%012x", i+1)] = fmt.Sprintf("pod-%02d", i+1)
	}
	runs := agentrun.New(store, capacityRunTransport{uids: uids}, slog.New(slog.DiscardHandler))
	admission.SetAgentConversations(runs)

	if _, err := store.CreateProfile(ctx, owner.ID, "summary", "", agentrun.ProfileContent{
		Name: "Summary", Model: "offline/smoke", SystemInstructions: "Summarize",
	}); err != nil {
		t.Fatal(err)
	}

	type sessionInfo struct {
		workerID      string
		podUID        string
		cid           string
		initialCursor int64
	}
	sessions := make([]sessionInfo, longPollSessions)
	for i := range longPollSessions {
		id := fmt.Sprintf("ctr-%012x", i+1)
		podUID := fmt.Sprintf("pod-%02d", i+1)
		if err := store.SetProfileAssignment(ctx, owner.ID, id, "summary", true); err != nil {
			t.Fatal(err)
		}
		scope := agentrun.Scope{
			Owner: owner.ID, WorkerID: id, PodUID: podUID,
			RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version},
		}
		receipt, err := runs.StartConversation(ctx, scope, "", agentrun.ConversationInput{
			DefinitionID: "summary", WorkspaceID: "ws-1", MessageID: "m0", Input: "seed",
		})
		if err != nil {
			t.Fatalf("seed conversation for %s: %v", id, err)
		}
		jobs, err := store.PendingAgentRuns(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, job := range jobs {
			if job.Run.Receipt.ConversationID == receipt.ConversationID {
				if err := store.RecordAgentRun(ctx, job, agentrun.Failed, "", "seed_done"); err != nil {
					t.Fatal(err)
				}
			}
		}
		snap, err := runs.Snapshot(ctx, agentrun.Scope{Owner: owner.ID, WorkerID: id, PodUID: podUID}, receipt.ConversationID)
		if err != nil {
			t.Fatal(err)
		}
		sessions[i] = sessionInfo{workerID: id, podUID: podUID, cid: receipt.ConversationID, initialCursor: snap.SnapshotCursor}
	}

	centralURI, err := url.Parse("spiffe://agent-platform/paseo-admission/central")
	if err != nil {
		t.Fatal(err)
	}
	centralLeaf := &x509.Certificate{URIs: []*url.URL{centralURI}}
	handler := httpapi.NewPaseoAdmissionHandler(admission)
	doHTTP := func(reqCtx context.Context, method, path, podUID string, body []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, bytes.NewReader(body)).WithContext(reqCtx)
		if podUID != "" {
			r.Header.Set(wire.PodHeader, podUID)
		}
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		r.TLS = &tls.ConnectionState{
			PeerCertificates: []*x509.Certificate{centralLeaf},
			VerifiedChains:   [][]*x509.Certificate{{centralLeaf}},
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	f.ResetStats()
	runCtx, stop := context.WithCancel(ctx)
	defer stop()

	sessionOK := make([]atomic.Int64, longPollSessions)
	sessionParkedRechecked := make([]atomic.Int64, longPollSessions)
	sessionEventWoken := make([]atomic.Int64, longPollSessions)
	sessionFinalCursor := make([]atomic.Int64, longPollSessions)
	sessionErr := make([]atomic.Int64, longPollSessions)
	producedEvents := make([]atomic.Int64, longPollSessions)
	var produceErr atomic.Int64
	var firstProduceErrMu sync.Mutex
	var firstProduceErr error
	var admitOK, admitErr, maxAdmitNs atomic.Int64
	var admittedMu sync.Mutex
	admittedWorkers := make(map[string]struct{}, workerCount)
	var bgWG sync.WaitGroup

	// 10 real HTTP GET /events?after=N&waitMs=4000 long-poll loops (8s HTTP timeout).
	for i := range longPollSessions {
		sess := sessions[i]
		sessionFinalCursor[i].Store(sess.initialCursor)
		bgWG.Go(func() {
			cursor := sess.initialCursor
			for runCtx.Err() == nil {
				beforeChecks := f.HistoryVerifyCount(sess.workerID)
				reqCtx, cancel := context.WithTimeout(runCtx, 8*time.Second)
				path := fmt.Sprintf("/internal/paseo/v1/workers/%s/agent-conversations/%s/events?after=%d&waitMs=4000",
					sess.workerID, sess.cid, cursor)
				w := doHTTP(reqCtx, http.MethodGet, path, sess.podUID, nil)
				cancel()
				if runCtx.Err() != nil {
					return
				}
				if w.Code != http.StatusOK {
					sessionErr[i].Add(1)
					continue
				}
				var page agentrun.EventPage
				if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
					sessionErr[i].Add(1)
					continue
				}
				checkDelta := f.HistoryVerifyCount(sess.workerID) - beforeChecks
				sessionOK[i].Add(1)
				if checkDelta == 2 {
					// Exactly 2 VerifyPaseoHistoryTarget calls prove WaitForEvents parked
					// and completed the post-park credential + Pod recheck.
					sessionParkedRechecked[i].Add(1)
					if len(page.Events) > 0 && page.Cursor > cursor {
						sessionEventWoken[i].Add(1)
					}
				}
				if page.Cursor > cursor {
					cursor = page.Cursor
					sessionFinalCursor[i].Store(cursor)
				}
			}
		})
	}

	// Periodically commit real SQLite events (staggered ~4s cadence per session,
	// matching ~15 QPS of 10 sustained active Custom long-poll sessions).
	// Never swallow producer errors during active test execution.
	bgWG.Go(func() {
		ticker := time.NewTicker(400 * time.Millisecond)
		defer ticker.Stop()
		idx := 0
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				i := idx % longPollSessions
				idx++
				sess := sessions[i]
				scope := agentrun.Scope{
					Owner: owner.ID, WorkerID: sess.workerID, PodUID: sess.podUID,
					RunCapabilities: agentrun.RunCapabilities{CustomRuntimeVersion: customruntime.Version},
				}
				rec, err := runs.StartConversation(runCtx, scope, sess.cid, agentrun.ConversationInput{
					MessageID: fmt.Sprintf("m-%d-%d", i, idx), Input: "ping",
				})
				if err != nil {
					if runCtx.Err() != nil {
						return
					}
					produceErr.Add(1)
					firstProduceErrMu.Lock()
					if firstProduceErr == nil {
						firstProduceErr = fmt.Errorf("StartConversation(%s): %w", sess.workerID, err)
					}
					firstProduceErrMu.Unlock()
					continue
				}
				if err := store.RecordAgentRun(runCtx, agentrun.Job{Run: agentrun.Run{Receipt: rec, Status: agentrun.Accepted}}, agentrun.Failed, "", "done"); err != nil {
					if runCtx.Err() != nil {
						return
					}
					produceErr.Add(1)
					firstProduceErrMu.Lock()
					if firstProduceErr == nil {
						firstProduceErr = fmt.Errorf("RecordAgentRun(%s): %w", sess.workerID, err)
					}
					firstProduceErrMu.Unlock()
					continue
				}
				producedEvents[i].Add(1)
			}
		}
	})

	// Continuous cross-Worker HTTP POST /internal/paseo/v1/remote-admit across all 30 Workers.
	bgWG.Go(func() {
		for i := 0; runCtx.Err() == nil; i++ {
			id := fmt.Sprintf("ctr-%012x", (i%workerCount)+1)
			wantUID := fmt.Sprintf("pod-%02d", (i%workerCount)+1)
			payload, _ := json.Marshal(map[string]string{
				"mode":     "online-v2",
				"host":     id + ".example.internal",
				"password": f.Password(id),
			})
			reqCtx, cancel := context.WithTimeout(runCtx, 8*time.Second)
			start := time.Now()
			w := doHTTP(reqCtx, http.MethodPost, "/internal/paseo/v1/remote-admit", "", payload)
			elapsed := time.Since(start).Nanoseconds()
			cancel()
			if runCtx.Err() != nil {
				return
			}
			for {
				prev := maxAdmitNs.Load()
				if elapsed <= prev || maxAdmitNs.CompareAndSwap(prev, elapsed) {
					break
				}
			}
			if w.Code != http.StatusOK {
				admitErr.Add(1)
				continue
			}
			var res usecase.PaseoAdmissionResult
			if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.Target.PodUID != wantUID {
				admitErr.Add(1)
				continue
			}
			admitOK.Add(1)
			admittedMu.Lock()
			admittedWorkers[id] = struct{}{}
			admittedMu.Unlock()
		}
	})

	// Run 2 consecutive ReconcileOnce cycles and directly verify that EVERY Worker
	// succeeded in both operator.Reconcile and SyncBridgeTarget on each cycle
	// (distinct from foreground Admit probes).
	var cycleDurations [2]time.Duration
	for cycle := range 2 {
		f.ResetCycleRecords()
		start := time.Now()
		if err := f.Reconciler().ReconcileOnce(ctx); err != nil {
			stop()
			bgWG.Wait()
			t.Fatalf("cycle %d ReconcileOnce: %v", cycle+1, err)
		}
		cycleDurations[cycle] = time.Since(start)
		rec := f.CycleRecordsSnapshot()
		for i := range workerCount {
			id := fmt.Sprintf("ctr-%012x", i+1)
			if rec.ReconcileOK[id] != 1 || rec.ReconcileErrs[id] != 0 {
				stop()
				bgWG.Wait()
				t.Fatalf("cycle %d: worker %s Reconcile ok=%d err=%d, want (1, 0)", cycle+1, id, rec.ReconcileOK[id], rec.ReconcileErrs[id])
			}
			if rec.SyncOK[id] != 1 || rec.SyncErrs[id] != 0 {
				stop()
				bgWG.Wait()
				t.Fatalf("cycle %d: worker %s SyncBridgeTarget ok=%d err=%d, want (1, 0)", cycle+1, id, rec.SyncOK[id], rec.SyncErrs[id])
			}
		}
	}

	stop()
	bgWG.Wait()

	writes, conflicts := f.ConfigMapStats()
	admittedMu.Lock()
	distinctAdmitted := len(admittedWorkers)
	admittedMu.Unlock()

	var totalSessOK, totalParkedRechecked, totalEventWoken, totalProduced, totalSessErr int64
	for i := range longPollSessions {
		totalSessOK += sessionOK[i].Load()
		totalParkedRechecked += sessionParkedRechecked[i].Load()
		totalEventWoken += sessionEventWoken[i].Load()
		totalProduced += producedEvents[i].Load()
		totalSessErr += sessionErr[i].Load()
	}

	t.Logf("30 Workers (10 OMP+20 Codex) x 2 cycles + 10 real HTTP long-poll + HTTP remote-admit: cycle1=%v cycle2=%v admit_ok=%d (distinct=%d) admit_err=%d max_admit=%v longpoll_ok=%d parked_rechecked=%d event_woken=%d produced=%d longpoll_err=%d cm_writes=%d cm_conflicts=%d",
		cycleDurations[0], cycleDurations[1], admitOK.Load(), distinctAdmitted, admitErr.Load(),
		time.Duration(maxAdmitNs.Load()), totalSessOK, totalParkedRechecked, totalEventWoken, totalProduced, totalSessErr, writes, conflicts)

	for cycle, d := range cycleDurations {
		if d >= environment.DefaultReconcileInterval {
			t.Fatalf("cycle %d exceeded 60s interval: %v", cycle+1, d)
		}
	}
	if writes != 0 || conflicts != 0 {
		t.Fatalf("steady-state 30-Worker cycles wrote/conflicted ConfigMap: writes=%d conflicts=%d", writes, conflicts)
	}
	if admitErr.Load() != 0 || admitOK.Load() == 0 || distinctAdmitted < 10 {
		t.Fatalf("HTTP remote-admit under 30-Worker load: ok=%d err=%d distinct=%d", admitOK.Load(), admitErr.Load(), distinctAdmitted)
	}
	if time.Duration(maxAdmitNs.Load()) >= 8*time.Second {
		t.Fatalf("max HTTP remote-admit latency exceeded 8s budget: %v", time.Duration(maxAdmitNs.Load()))
	}
	if produceErr.Load() != 0 {
		t.Fatalf("SQLite event producer failed %d times (first=%v)", produceErr.Load(), firstProduceErr)
	}
	for i := range longPollSessions {
		if sessionErr[i].Load() != 0 || producedEvents[i].Load() < 1 || sessionParkedRechecked[i].Load() < 2 || sessionEventWoken[i].Load() < 1 || sessionFinalCursor[i].Load() <= sessions[i].initialCursor {
			t.Fatalf("long-poll session %d (%s): ok=%d parked_rechecked=%d event_woken=%d produced=%d cursor=%d->%d err=%d",
				i, sessions[i].workerID, sessionOK[i].Load(), sessionParkedRechecked[i].Load(), sessionEventWoken[i].Load(),
				producedEvents[i].Load(), sessions[i].initialCursor, sessionFinalCursor[i].Load(), sessionErr[i].Load())
		}
	}
	data := f.TargetData(t)
	for i := range workerCount {
		id := fmt.Sprintf("ctr-%012x", i+1)
		want := k8s.ExpectedBridgeTargetJSON(id, fmt.Sprintf("pod-%02d", i+1))
		if data[id+".json"] != want {
			t.Fatalf("worker %s target lost under 30-Worker HTTP load: got %s", id, data[id+".json"])
		}
	}
}
