package accounts_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite/sqlitetest"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"golang.org/x/crypto/bcrypt"
)

func password(t *testing.T) string {
	t.Helper()
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}
func TestRevocationRejectsLateCredentials(t *testing.T) {
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	service, err := accounts.NewWithMinCostForTest(store)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := service.Initialize(ctx, "operator", password(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"change", "reset", "disable"} {
		t.Run(operation, func(t *testing.T) {
			issued, err := service.Create(ctx, admin.ID, operation)
			if err != nil {
				t.Fatal(err)
			}
			user, old := issued.User, issued.TemporaryPassword
			_, snapshot, err := service.Authenticate(ctx, operation, old)
			if err != nil {
				t.Fatal(err)
			}
			next := password(t)
			// A concurrent login can either fail or return an old credential. Neither
			// outcome may permit a request after the revoking operation has completed.
			var wg sync.WaitGroup
			var late accounts.Credential
			var loginErr error
			wg.Go(func() { _, late, loginErr = service.Authenticate(ctx, operation, old) })
			var renewed accounts.Credential
			switch operation {
			case "change":
				_, renewed, err = service.ChangePassword(ctx, user.ID, old, next)
			case "reset":
				_, err = service.ResetPassword(ctx, admin.ID, user.ID)
			case "disable":
				_, err = service.SetEnabled(ctx, admin.ID, user.ID, false)
			}
			if err != nil {
				t.Fatal(err)
			}
			wg.Wait()
			if _, err = service.Session(ctx, snapshot); !errors.Is(err, accounts.ErrUnauthorized) {
				t.Fatalf("revoked snapshot accepted: %v", err)
			}
			if operation == "change" {
				active, err := service.Session(ctx, renewed)
				if err != nil || active.MustChangePassword {
					t.Fatalf("renewed credential after password change invalid: user=%+v err=%v", active, err)
				}
			}
			if loginErr == nil {
				if _, err = service.Session(ctx, late); !errors.Is(err, accounts.ErrUnauthorized) {
					t.Fatal("late login bypassed revocation")
				}
			} else if !errors.Is(loginErr, accounts.ErrUnauthorized) {
				t.Fatal(loginErr)
			}
			if operation == "disable" {
				if _, _, err := service.Authenticate(ctx, operation, old); !errors.Is(err, accounts.ErrUnauthorized) {
					t.Fatalf("disabled account accepted its valid password: %v", err)
				}
				if _, err = service.SetEnabled(ctx, admin.ID, user.ID, true); err != nil {
					t.Fatal(err)
				}
				if _, err = service.Session(ctx, snapshot); !errors.Is(err, accounts.ErrUnauthorized) {
					t.Fatal("re-enable revived credential")
				}
			}
		})
	}
}
func TestAdministratorRenamePersistenceRecoveryAndAudit(t *testing.T) {
	ctx := context.Background()
	store, path := sqlitetest.New(t)
	service, err := accounts.New(store)
	if err != nil {
		t.Fatal(err)
	}
	old := password(t)
	admin, err := service.Initialize(ctx, "operator", old)
	if err != nil {
		t.Fatal(err)
	}
	if cost, err := bcrypt.Cost([]byte(admin.PasswordHash)); err != nil || cost != bcrypt.DefaultCost {
		t.Fatalf("production bcrypt cost=%d, want %d: %v", cost, bcrypt.DefaultCost, err)
	}
	_, credential, err := service.Authenticate(ctx, "operator", old)
	if err != nil {
		t.Fatal(err)
	}
	renamed, err := service.Rename(ctx, admin.ID, "renamed")
	if err != nil {
		t.Fatal(err)
	}
	if renamed.ID != admin.ID {
		t.Fatal("rename changed stable identity")
	}
	if _, err = service.Session(ctx, credential); err != nil {
		t.Fatal("rename revoked session")
	}
	if _, err = service.Initialize(ctx, "another", password(t)); !errors.Is(err, apperr.ErrConflict) {
		t.Fatal("duplicate administrator accepted")
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service, err = accounts.New(store)
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := service.Administrator(ctx)
	if err != nil || persisted.ID != admin.ID || persisted.Username != "renamed" {
		t.Fatalf("administrator lost across restart: %v", err)
	}
	if _, _, err = service.Authenticate(ctx, "operator", old); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("old name accepted")
	}
	if _, _, err = service.Authenticate(ctx, "renamed", old); err != nil {
		t.Fatal("restart overwrote password")
	}
	recovered := password(t)
	if err = service.Recover(ctx, recovered); err != nil {
		t.Fatal(err)
	}
	if _, err = service.Session(ctx, credential); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("recovery did not revoke old credential")
	}
	if _, _, err = service.Authenticate(ctx, "renamed", old); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatal("recovery retained old password")
	}
	current, _, err := service.Authenticate(ctx, "renamed", recovered)
	if err != nil || current.ID != admin.ID {
		t.Fatal("recovery changed identity or failed")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var who, target string
	if err := db.QueryRow(`SELECT who,target FROM audit_logs WHERE action='account.renamed'`).Scan(&who, &target); err != nil {
		t.Fatal(err)
	}
	if who != admin.ID || target != "account:"+admin.ID {
		t.Fatal("rename changed historical audit identity")
	}
}

func TestPasswordVerificationRejectsOverlongCandidate(t *testing.T) {
	ctx := context.Background()
	store, _ := sqlitetest.New(t)
	service, err := accounts.NewWithMinCostForTest(store)
	if err != nil {
		t.Fatal(err)
	}
	// 48 random ASCII bytes plus 24 UTF-8 bytes exercise the byte boundary.
	original := password(t) + strings.Repeat("界", 8)
	admin, err := service.Initialize(ctx, "operator", original)
	if err != nil {
		t.Fatal(err)
	}
	user, credential, err := service.Authenticate(ctx, "operator", original)
	if err != nil || user.ID != admin.ID {
		t.Fatalf("72-byte password rejected: %v", err)
	}
	overlong := original + "x"
	if _, _, err := service.Authenticate(ctx, "operator", overlong); !errors.Is(err, accounts.ErrUnauthorized) {
		t.Fatalf("overlong login candidate: %v", err)
	}
	if _, _, err := service.ChangePassword(ctx, admin.ID, overlong, password(t)); !errors.Is(err, accounts.ErrForbidden) {
		t.Fatalf("overlong current password: %v", err)
	}
	if _, _, err := service.Authenticate(ctx, "operator", original); err != nil {
		t.Fatalf("rejected candidate changed password: %v", err)
	}
	if _, err := service.Session(ctx, credential); err != nil {
		t.Fatalf("rejected candidate revoked session: %v", err)
	}
}

func TestNewWithMinCostForTestNotUsedInProduction(t *testing.T) {
	repoRoot := filepath.Join("..", "..", "..")
	serviceFile := filepath.Clean(filepath.Join(repoRoot, "internal", "controlplane", "accounts", "service.go"))
	fset := token.NewFileSet()
	scanned := 0
	foundDecl := false
	for _, dir := range []string{"cmd", "internal", "contracts"} {
		root := filepath.Join(repoRoot, dir)
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			scanned++
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			var allowedDeclName *ast.Ident
			if filepath.Clean(path) == serviceFile {
				for _, decl := range file.Decls {
					if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name != nil && fn.Name.Name == "NewWithMinCostForTest" {
						allowedDeclName = fn.Name
						foundDecl = true
						break
					}
				}
			}
			ast.Inspect(file, func(n ast.Node) bool {
				if ident, ok := n.(*ast.Ident); ok && ident.Name == "NewWithMinCostForTest" && ident != allowedDeclName {
					t.Errorf("production file %s references NewWithMinCostForTest", path)
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	if scanned == 0 {
		t.Fatal("production source scan checked zero files")
	}
	if !foundDecl {
		t.Fatal("expected NewWithMinCostForTest declaration in accounts/service.go")
	}
}
