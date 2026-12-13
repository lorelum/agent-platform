package k8s

import (
	"context"
	"errors"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
)

func TestSecretDeletePreconditions(t *testing.T) {
	ctx := context.Background()
	const id = "owned"
	resource := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	for _, entry := range []struct {
		name   string
		labels map[string]string
		delete func(*Client, *OMPSecrets) error
	}{
		{OMPProfileSecretName(id), ompProfileSecretLabels(id), func(_ *Client, s *OMPSecrets) error { return s.DeleteProfileSecrets(ctx, id) }},
		{OMPModelsSecretName(id), ompInstanceSecretLabels(id), func(_ *Client, s *OMPSecrets) error { return s.DeleteInstanceModels(ctx, id) }},
		{environment.IPCSecretName(id), ipcSecretLabels(id), func(c *Client, _ *OMPSecrets) error { return c.DeleteIPCToken(ctx, id) }},
	} {
		for _, race := range []string{"unchanged", "replacement", "updated", "notfound"} {
			t.Run(entry.name+"/"+race, func(t *testing.T) {
				c, cs := newFakeOperator(t)
				secrets, err := NewOMPSecrets(c)
				if err != nil {
					t.Fatal(err)
				}
				old := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
					Name: entry.name, Namespace: c.namespace, Labels: entry.labels, UID: "original", ResourceVersion: "1",
				}}
				if err := cs.Tracker().Add(old); err != nil {
					t.Fatal(err)
				}
				current := old.DeepCopy()
				deleteCalls := 0
				cs.PrependReactor("delete", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
					del := action.(k8stesting.DeleteAction)
					deleteCalls++
					if deleteCalls == 1 {
						switch race {
						case "replacement", "notfound":
							if err := cs.Tracker().Delete(resource, del.GetNamespace(), del.GetName()); err != nil {
								t.Fatal(err)
							}
							if race == "replacement" {
								current.UID, current.ResourceVersion = "replacement", "2"
								if err := cs.Tracker().Create(resource, current, del.GetNamespace()); err != nil {
									t.Fatal(err)
								}
							}
						case "updated":
							current.ResourceVersion = "2"
							if err := cs.Tracker().Update(resource, current, del.GetNamespace()); err != nil {
								t.Fatal(err)
							}
						}
					}
					live, err := cs.Tracker().Get(resource, del.GetNamespace(), del.GetName())
					if err != nil {
						return true, nil, err
					}
					sec := live.(*corev1.Secret)
					pre := del.GetDeleteOptions().Preconditions
					if pre != nil && (pre.UID != nil && *pre.UID != sec.UID || pre.ResourceVersion != nil && *pre.ResourceVersion != sec.ResourceVersion) {
						return true, nil, apierrors.NewConflict(resource.GroupResource(), del.GetName(), errors.New("delete precondition failed"))
					}
					return false, nil, nil
				})

				err = entry.delete(c, secrets)
				got, getErr := cs.CoreV1().Secrets(c.namespace).Get(ctx, entry.name, metav1.GetOptions{})
				if race == "replacement" || race == "updated" {
					if !apierrors.IsConflict(err) || errors.Unwrap(err) == nil || getErr != nil || got.UID != current.UID || got.ResourceVersion != current.ResourceVersion {
						t.Fatalf("want wrapped conflict and current Secret preserved, got delete=%v, get=%v", err, getErr)
					}
				} else if err != nil || !apierrors.IsNotFound(getErr) {
					t.Fatalf("want successful deletion and absent Secret, got delete=%v, get=%v", err, getErr)
				}
				for _, action := range cs.Actions() {
					if del, ok := action.(k8stesting.DeleteAction); ok {
						pre := del.GetDeleteOptions().Preconditions
						if pre == nil || pre.UID == nil || pre.ResourceVersion == nil || *pre.UID != old.UID || *pre.ResourceVersion != old.ResourceVersion {
							t.Fatal("delete did not use both preconditions from the checked Secret")
						}
					}
				}
				if deleteCalls != 1 {
					t.Fatalf("got %d delete attempts, want one", deleteCalls)
				}
			})
		}
	}
}
