package environment

import "errors"

// 操作语义 typed error（与 logs.go 的 ErrUnsupportedFramework 并列）。
var (
	ErrInvalidSpec            = errors.New("k8s: invalid worker spec")
	ErrConflict               = errors.New("k8s: object exists with different ownership")
	ErrIncomplete             = errors.New("k8s: worker object set incomplete")
	ErrFormerWorkerPodPending = errors.New("k8s: former worker Pod has not exited")
	ErrObjectNotFound         = errors.New("k8s: object not found")
	ErrImagePullBackoff       = errors.New("k8s: image pull backoff")
	ErrQuotaExceeded          = errors.New("k8s: quota exceeded")
	ErrPVCConflict            = errors.New("k8s: pvc conflict")
	ErrSpecDrift              = errors.New("k8s: immutable spec drift")
)
