package workerbridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"golang.org/x/sys/unix"
)

const (
	workerContent  = "/var/lib/worker-content"
	nativeSkills   = workerContent + "/skills"
	bundledSkills  = "/opt/paseo-worker-assets/skills"
	skillFile      = "SKILL.md"
	skillOwnerFile = ".ap-paseo-skill-v1"
	maxSkillBytes  = 128 << 10
	maxSkillCount  = 64
	noLink         = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS
	sameMount      = noLink | unix.RESOLVE_NO_XDEV
)

var errSkillsConflict = errors.New("protected skill content")

type workerSkills struct {
	volume    *os.File
	directory *os.File
	source    *os.File
	available []string
}

func (s *workerSkills) close() {
	s.source.Close()
	s.directory.Close()
	s.volume.Close()
}

func skillsDirAt(dir int, path string, resolve uint64) (*os.File, error) {
	fd, err := unix.Openat2(dir, path, &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: resolve,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func openResidentSkills() (*workerSkills, error) {
	lib, err := skillsDirAt(unix.AT_FDCWD, "/var/lib", unix.RESOLVE_NO_SYMLINKS)
	if err != nil {
		return nil, err
	}
	defer lib.Close()
	volume, err := skillsDirAt(int(lib.Fd()), "worker-content", noLink)
	if err != nil {
		return nil, err
	}
	defer func() {
		if volume != nil {
			volume.Close()
		}
	}()
	var parent, mounted unix.Statx_t
	for i, fd := range [...]int{int(lib.Fd()), int(volume.Fd())} {
		result := [...]*unix.Statx_t{&parent, &mounted}[i]
		if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, result); err != nil {
			return nil, err
		}
		if result.Mask&unix.STATX_MNT_ID == 0 {
			return nil, fmt.Errorf("cannot verify Worker content mount")
		}
	}
	if parent.Mnt_id == mounted.Mnt_id {
		return nil, fmt.Errorf("Worker content is not mounted")
	}
	agents, err := skillsDirAt(unix.AT_FDCWD, "/root/.agents", unix.RESOLVE_NO_SYMLINKS)
	if err != nil {
		return nil, err
	}
	defer agents.Close()
	var link [len(nativeSkills) + 1]byte
	n, err := unix.Readlinkat(int(agents.Fd()), "skills", link[:])
	if err != nil {
		return nil, err
	}
	if string(link[:n]) != nativeSkills {
		return nil, fmt.Errorf("native discovery does not use the Worker content mount")
	}
	store, err := newWorkerSkills(volume, bundledSkills)
	if err != nil {
		return nil, err
	}
	volume = nil // owned by store
	return store, nil
}

// newWorkerSkills takes ownership of volume only on success.
func newWorkerSkills(volume *os.File, sourcePath string) (*workerSkills, error) {
	directory, err := skillsDirAt(int(volume.Fd()), "skills", sameMount)
	if err != nil {
		return nil, err
	}
	source, err := skillsDirAt(unix.AT_FDCWD, sourcePath, unix.RESOLVE_NO_SYMLINKS)
	if err != nil {
		directory.Close()
		return nil, err
	}
	catalog, err := skillCatalog(source)
	if err != nil {
		source.Close()
		directory.Close()
		return nil, err
	}
	return &workerSkills{volume: volume, directory: directory, source: source, available: catalog}, nil
}

func skillCatalog(source *os.File) ([]string, error) {
	// Readdirnames bounds allocations before validation. The image layout is fixed.
	names, err := source.Readdirnames(maxSkillCount + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(names) == 0 || len(names) > maxSkillCount {
		return nil, fmt.Errorf("invalid bundled skills count")
	}
	for _, name := range names {
		if !validWriterKey(name) || name == "paseo-worker-orchestration" {
			return nil, fmt.Errorf("invalid bundled skill name")
		}
	}
	slices.Sort(names)
	return names, nil
}

func procFD(file *os.File) string {
	return "/proc/self/fd/" + strconv.FormatUint(uint64(file.Fd()), 10)
}

func readSkillFile(dir *os.File, name string, limit int64) ([]byte, error) {
	// Open for metadata first so a FIFO or a device never gets opened for I/O.
	fd, err := unix.Openat2(int(dir.Fd()), name, &unix.OpenHow{
		Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: sameMount,
	})
	if err != nil {
		return nil, err
	}
	path := os.NewFile(uintptr(fd), name)
	defer path.Close()
	info, err := path.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errSkillsConflict
	}
	file, err := os.Open(procFD(path))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, errSkillsConflict
	}
	return data, err
}

func (s *workerSkills) bundle(name string) ([]byte, error) {
	dir, err := skillsDirAt(int(s.source.Fd()), name, sameMount)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.Readdirnames(2)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) != 1 || entries[0] != skillFile {
		return nil, fmt.Errorf("unsupported bundled skill layout")
	}
	return readSkillFile(dir, skillFile, maxSkillBytes)
}

type installedSkill struct {
	present bool
	owned   bool
	clean   bool
	digest  [sha256.Size]byte
}

func inspectInstalledSkill(root *os.File, name string) (installedSkill, error) {
	dir, err := skillsDirAt(int(root.Fd()), name, sameMount)
	switch {
	case errors.Is(err, unix.ENOENT):
		return installedSkill{}, nil
	case errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ELOOP), errors.Is(err, unix.EXDEV):
		return installedSkill{present: true}, nil
	case err != nil:
		return installedSkill{}, err
	}
	defer dir.Close()
	state := installedSkill{present: true}
	marker, err := readSkillFile(dir, skillOwnerFile, 2*sha256.Size)
	if absentOrProtected(err) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	n, err := hex.Decode(state.digest[:], marker)
	if err != nil || n != sha256.Size {
		return state, nil
	}
	state.owned = true
	entries, err := dir.Readdirnames(3)
	if err != nil && !errors.Is(err, io.EOF) {
		return state, err
	}
	if len(entries) != 2 || !((entries[0] == skillFile && entries[1] == skillOwnerFile) ||
		(entries[0] == skillOwnerFile && entries[1] == skillFile)) {
		return state, nil
	}
	data, err := readSkillFile(dir, skillFile, maxSkillBytes)
	if absentOrProtected(err) {
		return state, nil
	}
	state.clean = err == nil && sha256.Sum256(data) == state.digest
	return state, err
}

func absentOrProtected(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) ||
		errors.Is(err, unix.EXDEV) || errors.Is(err, errSkillsConflict)
}

func (s *workerSkills) status(ctx context.Context, selection skillsSelection) (skillsStatus, error) {
	status := skillsStatus{State: "not-installed", Available: s.available, Ops: []skillOperation{}, Installed: []string{}}
	for _, name := range s.available {
		if err := ctx.Err(); err != nil {
			return skillsStatus{}, err
		}
		entry, err := inspectInstalledSkill(s.directory, name)
		if err != nil {
			return skillsStatus{}, err
		}
		if entry.owned {
			status.Installed = append(status.Installed, name)
		}
		desired := selection.Mode == "all" || selection.Names.contains(name)
		switch {
		case desired && !entry.owned:
			status.Ops = append(status.Ops, skillOperation{Kind: "add", Name: name})
		case desired:
			bundle, err := s.bundle(name)
			if err != nil {
				return skillsStatus{}, err
			}
			if !entry.clean || sha256.Sum256(bundle) != entry.digest {
				status.Ops = append(status.Ops, skillOperation{Kind: "update", Name: name})
			}
		case entry.owned:
			status.Ops = append(status.Ops, skillOperation{Kind: "delete", Name: name})
		}
	}
	if len(status.Installed) > 0 {
		status.State = "up-to-date"
		if len(status.Ops) > 0 {
			status.State = "drift"
		}
	}
	return status, nil
}

func (s *workerSkills) apply(ctx context.Context, request skillsRequest) (skillsStatus, *skillConfirmation, error) {
	selection := request.Selection
	if request.Op == "uninstall" {
		selection = skillsSelection{Mode: "custom", Names: skillNames{}}
	}
	status, err := s.status(ctx, selection)
	if err != nil || request.Op == "status" {
		return status, nil, err
	}
	if request.Op == "save" {
		var removals []string
		missingConfirmation := false
		for _, op := range status.Ops {
			if op.Kind == "delete" {
				removals = append(removals, op.Name)
				missingConfirmation = missingConfirmation || !request.ConfirmedRemovals.contains(op.Name)
			}
		}
		if missingConfirmation {
			status, err := s.status(ctx, *request.PreviousSelection)
			return status, &skillConfirmation{Removals: removals}, err
		}
	}

	// Reject collisions before applying any of the plan. Recheck entries after
	// detaching them because AP provisioning does not take this handler's lock.
	plan := status.Ops[:0]
	for _, op := range status.Ops {
		if request.Op == "reconcile" && op.Kind == "delete" {
			continue
		}
		entry, err := inspectInstalledSkill(s.directory, op.Name)
		if err != nil {
			return skillsStatus{}, nil, err
		}
		if op.Kind == "add" && entry.present || op.Kind != "add" && !entry.clean {
			return skillsStatus{}, nil, errSkillsConflict
		}
		plan = append(plan, op)
	}
	for _, op := range plan {
		if err := ctx.Err(); err != nil {
			return skillsStatus{}, nil, err
		}
		if err := s.mutate(ctx, op); err != nil {
			return skillsStatus{}, nil, err
		}
	}
	status, err = s.status(ctx, request.Selection)
	return status, nil, err
}

func (s *workerSkills) mutate(ctx context.Context, op skillOperation) (result error) {
	// Stage on the same PVC outside native discovery. Never recursively delete
	// a detached tree: only remove the two files certified by its ownership record.
	stagePath, err := os.MkdirTemp(procFD(s.volume), ".paseo-skill-")
	if err != nil {
		return err
	}
	stage, err := skillsDirAt(int(s.volume.Fd()), filepath.Base(stagePath), sameMount)
	if err != nil {
		return err
	}
	defer stage.Close()
	defer func() {
		cleanup := os.RemoveAll(filepath.Join(procFD(stage), "next"))
		result = errors.Join(result, cleanup)
		// If an external replacement prevented safe restoration, preserve the detached tree.
		if err := os.Remove(stagePath); err != nil {
			result = errors.Join(result, err)
		}
	}()
	stageFD, skillsFD := int(stage.Fd()), int(s.directory.Fd())
	if op.Kind != "delete" {
		if err := s.stageSkill(stage, op.Name); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if op.Kind != "add" {
		if err := unix.Renameat2(skillsFD, op.Name, stageFD, "previous", unix.RENAME_NOREPLACE); err != nil {
			if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EBUSY) {
				return errSkillsConflict
			}
			return err
		}
		committed := false
		defer func() {
			if !committed {
				result = errors.Join(result, unix.Renameat2(stageFD, "previous", skillsFD, op.Name, unix.RENAME_NOREPLACE))
			}
		}()
		entry, err := inspectInstalledSkill(stage, "previous")
		if err != nil {
			return err
		}
		if !entry.clean {
			return errSkillsConflict
		}
		if op.Kind == "update" {
			if err := publishSkill(stageFD, skillsFD, op.Name); err != nil {
				return err
			}
		}
		committed = true
		return errors.Join(s.directory.Sync(), discardOwnedSkill(stage))
	}
	if err := publishSkill(stageFD, skillsFD, op.Name); err != nil {
		return err
	}
	return s.directory.Sync()
}

func (s *workerSkills) stageSkill(stage *os.File, name string) error {
	content, err := s.bundle(name)
	if err != nil {
		return err
	}
	if err := unix.Mkdirat(int(stage.Fd()), "next", 0755); err != nil {
		return err
	}
	next, err := skillsDirAt(int(stage.Fd()), "next", sameMount)
	if err != nil {
		return err
	}
	defer next.Close()
	sum := sha256.Sum256(content)
	marker := make([]byte, hex.EncodedLen(len(sum)))
	hex.Encode(marker, sum[:])
	if err := writeSkillFile(next, skillFile, content); err != nil {
		return err
	}
	if err := writeSkillFile(next, skillOwnerFile, marker); err != nil {
		return err
	}
	return next.Sync()
}

func writeSkillFile(dir *os.File, name string, data []byte) error {
	file, err := os.OpenFile(filepath.Join(procFD(dir), name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err != nil {
		return errors.Join(err, file.Close())
	}
	return errors.Join(file.Sync(), file.Close())
}

func publishSkill(stageFD, skillsFD int, name string) error {
	err := unix.Renameat2(stageFD, "next", skillsFD, name, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EEXIST) || errors.Is(err, unix.EBUSY) {
		return errSkillsConflict
	}
	return err
}

func discardOwnedSkill(stage *os.File) error {
	prev, err := skillsDirAt(int(stage.Fd()), "previous", sameMount)
	if err != nil {
		return err
	}
	defer prev.Close()
	for _, name := range [...]string{skillFile, skillOwnerFile} {
		if err := unix.Unlinkat(int(prev.Fd()), name, 0); err != nil {
			return err
		}
	}
	return unix.Unlinkat(int(stage.Fd()), "previous", unix.AT_REMOVEDIR)
}
