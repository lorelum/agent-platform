package k8s

import (
	"context"
	"errors"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestGetOrCreateReadBackReuse 幂等重入语义（review #88 F1）：已存在 → 读回
// 复用，不重生成不覆盖（覆盖 = 隐式轮换）。
func TestGetOrCreateReadBackReuse(t *testing.T) {
	c, _ := newFakeOperator(t)
	ctx := context.Background()

	first, err := c.GetOrCreateIPCToken(ctx, "ctr-a")
	if err != nil {
		t.Fatalf("首次 GetOrCreate: %v", err)
	}
	second, err := c.GetOrCreateIPCToken(ctx, "ctr-a")
	if err != nil {
		t.Fatalf("重入 GetOrCreate: %v", err)
	}
	if first == "" || first != second {
		t.Errorf("重入应读回同一 token（首次 %d 字节，重入 %d 字节）", len(first), len(second))
	}
	// Get 同源。
	got, err := c.GetIPCToken(ctx, "ctr-a")
	if err != nil || got != first {
		t.Errorf("Get 应读回同值: err=%v 同值=%v", err, got == first)
	}
}

// TestGetOrCreateForeignSecret 陌生 Secret（归属标签不符）：不读数据、
// 不覆盖，environment.ErrConflict。
func TestGetOrCreateForeignSecret(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ctr-a-ipc", Labels: map[string]string{"owner": "someone-else"}},
		Data:       map[string][]byte{IPCSecretKey: []byte("foreign-token")},
	}
	if _, err := cs.CoreV1().Secrets("agents").Create(ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatalf("预置陌生 secret: %v", err)
	}
	tok, err := c.GetOrCreateIPCToken(ctx, "ctr-a")
	if !errors.Is(err, environment.ErrConflict) {
		t.Fatalf("期望 environment.ErrConflict，实际 err=%v tok=%q", err, tok)
	}
	sec, _ := cs.CoreV1().Secrets("agents").Get(ctx, "ctr-a-ipc", metav1.GetOptions{})
	if string(sec.Data[IPCSecretKey]) != "foreign-token" {
		t.Errorf("陌生 secret 被改写（红线）")
	}
}

// TestGetIPCTokenNotFound 不存在显式 environment.ErrObjectNotFound。
func TestGetIPCTokenNotFound(t *testing.T) {
	c, _ := newFakeOperator(t)
	if _, err := c.GetIPCToken(context.Background(), "ctr-none"); !errors.Is(err, environment.ErrObjectNotFound) {
		t.Errorf("期望 environment.ErrObjectNotFound，实际 %v", err)
	}
}

// TestTokenInvalidEmpty 键缺失/为空 → ErrTokenInvalid（fail-closed，不覆盖）。
func TestTokenInvalidEmpty(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	empty := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ctr-a-ipc", Labels: ipcSecretLabels("ctr-a")},
		Data:       map[string][]byte{IPCSecretKey: []byte(" ")},
	}
	if _, err := cs.CoreV1().Secrets("agents").Create(ctx, empty, metav1.CreateOptions{}); err != nil {
		t.Fatalf("预置空 token secret: %v", err)
	}
	if _, err := c.GetOrCreateIPCToken(ctx, "ctr-a"); !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("期望 ErrTokenInvalid，实际 %v", err)
	}
}

// TestDeleteIPCToken 删除幂等 + 归属校验（陌生不删）。
func TestDeleteIPCToken(t *testing.T) {
	c, cs := newFakeOperator(t)
	ctx := context.Background()
	if _, err := c.GetOrCreateIPCToken(ctx, "ctr-a"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	if err := c.DeleteIPCToken(ctx, "ctr-a"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := cs.CoreV1().Secrets("agents").Get(ctx, "ctr-a-ipc", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("secret 未删除: %v", err)
	}
	if err := c.DeleteIPCToken(ctx, "ctr-a"); err != nil {
		t.Errorf("重复 Delete 应幂等: %v", err)
	}
	// 陌生 secret：environment.ErrConflict 且不删。
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "ctr-b-ipc", Labels: map[string]string{"owner": "other"}},
		Data:       map[string][]byte{IPCSecretKey: []byte("x")},
	}
	if _, err := cs.CoreV1().Secrets("agents").Create(ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatalf("预置: %v", err)
	}
	if err := c.DeleteIPCToken(ctx, "ctr-b"); !errors.Is(err, environment.ErrConflict) {
		t.Errorf("期望 environment.ErrConflict，实际 %v", err)
	}
	if _, err := cs.CoreV1().Secrets("agents").Get(ctx, "ctr-b-ipc", metav1.GetOptions{}); err != nil {
		t.Errorf("陌生 secret 被删除: %v", err)
	}
}

// TestIPCTokenSourceWatch 轮换信号：MODIFIED 触发回调；cancel 停止观察。
func TestIPCTokenSourceWatch(t *testing.T) {
	c, cs := newFakeOperator(t)
	src, err := NewIPCTokenSource(c)
	if err != nil {
		t.Fatalf("NewIPCTokenSource: %v", err)
	}
	ctx := context.Background()
	if _, err := c.GetOrCreateIPCToken(ctx, "ctr-a"); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	events := make(chan struct{}, 8)
	cancel := src.Watch("ctr-a", func() { events <- struct{}{} })
	defer cancel()
	time.Sleep(200 * time.Millisecond) // 等 watch 订阅就绪（fake tracker 只广播给已订阅者）

	// 轮换（live patch 语义：Update token）。
	sec, err := cs.CoreV1().Secrets("agents").Get(ctx, "ctr-a-ipc", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	sec.Data[IPCSecretKey] = []byte("rotated-token")
	if _, err := cs.CoreV1().Secrets("agents").Update(ctx, sec, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update: %v", err)
	}
	select {
	case <-events:
	case <-time.After(3 * time.Second):
		t.Fatalf("轮换后 3s 未收到 watch 回调")
	}
}
