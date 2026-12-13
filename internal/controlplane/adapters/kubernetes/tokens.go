package k8s

import (
	"context"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/workerops"
)

// owned IPC Secret（ADR 0005 决策 4）：per-worker <containerID>-ipc，key token。
// 值只经内存（GetOrCreate → hello），不入 SQLite / 日志 / manifests（红线）；
// 轮换 = 集群侧 live patch + watch 触发 make-before-break 重连。
const (
	// IPCSecretKey Secret 内 token 的键名。
	IPCSecretKey = "token"
	// watchRetryDelay watch 流断开后的重建退避（固定短退避；信号缺失由
	// Manager 的 auth-reject 标脏路径兜底，不依赖 watch 永续）。
	watchRetryDelay = 5 * time.Second
)

// ErrTokenInvalid owned Secret 存在但 token 键缺失/为空（fail-closed：不静默
// 覆盖——覆盖等于隐式轮换；人工恢复 = 删 Secret 后重试）。
var ErrTokenInvalid = errors.New("k8s: ipc token invalid")

// ipcSecretLabels 归属标签三键（与 Delete/MarkOrphan 校验集一致；framework
// 不在此层可知，container-id 已唯一锚定归属）。
func ipcSecretLabels(containerID string) map[string]string {
	return map[string]string{
		LabelManagedBy:   ManagedByValue,
		LabelContainerID: containerID,
		LabelWorker:      containerID,
	}
}

// GetOrCreateIPCToken 读回或生成（review #88 F1 幂等重入语义）：Secret 已存在
// → 归属校验后读回复用，不重生成不覆盖；不存在 → crypto/rand 生成并创建；
// 并发创建撞 AlreadyExists → 重读复用。
func (c *Client) GetOrCreateIPCToken(ctx context.Context, containerID string) (string, error) {
	if containerID == "" {
		return "", fmt.Errorf("%w: ipc secret 缺少 container id", environment.ErrInvalidSpec)
	}
	name := environment.IPCSecretName(containerID)
	sec, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		token, err := workerops.NewIPCToken()
		if err != nil {
			return "", err
		}
		obj := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: ipcSecretLabels(containerID)},
			// 直接写 Data（不走 StringData 便利字段——fake clientset 不执行
			// API server 的 StringData→Data 合并，读写两侧保持同一形态）
			Data: map[string][]byte{IPCSecretKey: []byte(token)},
		}
		if _, err := c.clientset.CoreV1().Secrets(c.namespace).Create(ctx, obj, metav1.CreateOptions{}); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return c.GetIPCToken(ctx, containerID)
			}
			return "", fmt.Errorf("create ipc secret %s: %w", name, err)
		}
		return token, nil
	case err != nil:
		return "", fmt.Errorf("get ipc secret %s: %w", name, err)
	}
	return tokenFromSecret(containerID, sec)
}

// GetIPCToken 读取现值（不存在显式 environment.ErrObjectNotFound）。
func (c *Client) GetIPCToken(ctx context.Context, containerID string) (string, error) {
	if containerID == "" {
		return "", fmt.Errorf("%w: ipc secret 缺少 container id", environment.ErrInvalidSpec)
	}
	name := environment.IPCSecretName(containerID)
	sec, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", fmt.Errorf("%w: ipc secret %s", environment.ErrObjectNotFound, name)
	}
	if err != nil {
		return "", fmt.Errorf("get ipc secret %s: %w", name, err)
	}
	return tokenFromSecret(containerID, sec)
}

// tokenFromSecret 归属校验 + 取值。陌生 Secret 不读数据（防串号）；token 键
// 缺失/为空 → ErrTokenInvalid（不覆盖——空值本就无法通过 hello，F2 双侧拒绝）。
func tokenFromSecret(containerID string, sec *corev1.Secret) (string, error) {
	if err := verifyOwnership("ipc secret", sec.Name, sec.Labels, ipcSecretLabels(containerID)); err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(sec.Data[IPCSecretKey]))
	if tok == "" {
		return "", fmt.Errorf("%w: secret %s 键 %s 缺失/为空", ErrTokenInvalid, sec.Name, IPCSecretKey)
	}
	return tok, nil
}

// DeleteIPCToken 撤销 owned Secret（Release 路径）。两阶段：归属校验通过才删
// （与 environment.WorkerOperator.Delete 同防误删陌生对象）；不存在幂等返回 nil。
func (c *Client) DeleteIPCToken(ctx context.Context, containerID string) error {
	if containerID == "" {
		return fmt.Errorf("%w: ipc secret 缺少 container id", environment.ErrInvalidSpec)
	}
	name := environment.IPCSecretName(containerID)
	sec, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get ipc secret %s: %w", name, err)
	}
	if err := verifyOwnership("ipc secret", sec.Name, sec.Labels, ipcSecretLabels(containerID)); err != nil {
		return err
	}
	uid, rv := sec.UID, sec.ResourceVersion
	if err := c.clientset.CoreV1().Secrets(c.namespace).Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete ipc secret %s: %w", name, err)
	}
	return nil
}

// IPCTokenSource workerops.TokenSource 的集群实现：包装 Client 的 Secret 操作
// （main 装配，Manager 与 registrar 共用同一 Client）。
type IPCTokenSource struct {
	client *Client
}

// NewIPCTokenSource 构造 TokenSource（client 非 nil fail-closed）。
func NewIPCTokenSource(c *Client) (*IPCTokenSource, error) {
	if c == nil {
		return nil, errors.New("k8s: nil client")
	}
	return &IPCTokenSource{client: c}, nil
}

func (s *IPCTokenSource) GetOrCreate(ctx context.Context, containerID string) (string, error) {
	return s.client.GetOrCreateIPCToken(ctx, containerID)
}

func (s *IPCTokenSource) Delete(ctx context.Context, containerID string) error {
	return s.client.DeleteIPCToken(ctx, containerID)
}

// Watch 观察 owned Secret 变化（轮换/删除触发）。fieldSelector 按名精确匹配；
// watch 流断开自动重建（固定短退避）；建立初期的 ADD 也会触发一次回调——
// 消费方（Manager）重读即自愈，至多引起一次多余重连尝试，无正确性影响。
func (s *IPCTokenSource) Watch(containerID string, onChange func()) (cancel func()) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		name := environment.IPCSecretName(containerID)
		for {
			if ctx.Err() != nil {
				return
			}
			w, err := s.client.clientset.CoreV1().Secrets(s.client.namespace).Watch(ctx, metav1.ListOptions{
				FieldSelector: "metadata.name=" + name,
			})
			if err != nil {
				if !sleepCtx(ctx, watchRetryDelay) {
					return
				}
				continue
			}
			for ev := range w.ResultChan() {
				if ctx.Err() != nil {
					break
				}
				switch ev.Type {
				case watch.Added, watch.Modified, watch.Deleted:
					onChange()
				}
			}
			w.Stop()
			if !sleepCtx(ctx, watchRetryDelay) {
				return
			}
		}
	}()
	return cancel
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
