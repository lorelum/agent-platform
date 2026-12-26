package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

func main() {
	var (
		baseURL            string
		template           string
		tokenEnv           string
		caFile             string
		outDir             string
		timeout            time.Duration
		httpTimeout        time.Duration
		streamTimeout      time.Duration
		ttlSeconds         int
		idleTimeoutSeconds int
	)

	flag.StringVar(&baseURL, "base-url", "", "Required: Control Plane base URL (e.g. https://ap.example.internal)")
	flag.StringVar(&template, "template", "", "Required: Pinned offline Sandbox template name")
	flag.StringVar(&tokenEnv, "token-env", "AP_SANDBOX_TOKEN", "Environment variable holding the Sandbox Caller Bearer token")
	flag.StringVar(&caFile, "ca-file", "", "Optional PEM CA certificate file for verifying private HTTPS endpoints")
	flag.StringVar(&outDir, "out-dir", "", "Optional directory for verified delivery artifacts (defaults to a temporary directory cleaned on success)")
	flag.DurationVar(&timeout, "timeout", 5*time.Minute, "Overall bounded smoke execution timeout")
	flag.DurationVar(&httpTimeout, "http-timeout", 45*time.Second, "Per-request timeout for control/log/waitMs calls")
	flag.DurationVar(&streamTimeout, "stream-timeout", 330*time.Second, "Per-request timeout for upload/export streaming calls")
	flag.IntVar(&ttlSeconds, "ttl-seconds", 600, "Sandbox TTL seconds (60..limits.ttlSeconds.max; deployment default cap 7200, ceiling 28800)")
	flag.IntVar(&idleTimeoutSeconds, "idle-timeout-seconds", 300, "Sandbox idle timeout seconds (30..1800)")
	flag.Parse()

	if strings.TrimSpace(baseURL) == "" || strings.TrimSpace(template) == "" {
		fmt.Fprintln(os.Stderr, "error: -base-url and -template are required")
		flag.Usage()
		os.Exit(2)
	}
	token := strings.TrimSpace(os.Getenv(tokenEnv))
	if token == "" {
		fmt.Fprintf(os.Stderr, "error: environment variable %s is empty\n", tokenEnv)
		os.Exit(2)
	}

	cleanupOutDir := false
	if outDir == "" {
		d, err := os.MkdirTemp("", "ap-sandbox-smoke-*")
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: create temp out-dir: %v\n", err)
			os.Exit(1)
		}
		outDir = d
		cleanupOutDir = true
	}

	client, err := NewClient(baseURL, token, caFile, httpTimeout, streamTimeout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: init client: %v\n", err)
		os.Exit(2)
	}
	runner, err := NewSmokeRunner(client, RunOptions{
		BaseURL:            strings.TrimRight(baseURL, "/"),
		Template:           template,
		OutDir:             outDir,
		TTLSeconds:         ttlSeconds,
		IdleTimeoutSeconds: idleTimeoutSeconds,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: init runner: %v\n", err)
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	err = runner.Run(ctx)
	rec := runner.Record()
	fmt.Printf("run_id=%s sandbox_id=%s pod_uid=%s state=%s termination_reason=%s\n",
		rec.RunID, rec.SandboxID, rec.PodUID, rec.State, rec.TerminationReason)
	fmt.Printf("keys create=%s upload_dir=%s upload_file=%s exec1=%s exec2=%s\n",
		rec.CreateKey, rec.UploadDirKey, rec.UploadFileKey, rec.Exec1Key, rec.Exec2Key)
	fmt.Printf("execs exec1=%s exec2=%s export_bytes=%d export_entries=%d export_sha256=%s\n",
		rec.Exec1ID, rec.Exec2ID, rec.ExportBytes, rec.ExportEntries, rec.ExportSHA256)
	fmt.Printf("timings_ms=%v delivered=%t deleted=%t\n", rec.TimingsMs, rec.Delivered, rec.Deleted)

	if len(rec.Recovered) > 0 {
		fmt.Fprintf(os.Stderr, "ambiguous_responses=%q (checked by key, not replayed)\n", rec.Recovered)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "result=FAIL err=%v\n", err)
		fmt.Fprintf(os.Stderr, "diagnostics_dir=%s deadline_at=%s\n", outDir, rec.DeadlineAt)
		os.Exit(1)
	}
	if cleanupOutDir {
		_ = os.RemoveAll(outDir)
	} else {
		fmt.Printf("artifacts_dir=%s\n", outDir)
	}
	fmt.Println("result=PASS")
}
