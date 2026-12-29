package sandboxdaemon

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

// StreamLimits bounds upload and export sizes and timeouts. Zero fields default
// to the frozen protocol v1 constants in daemonv1.
type StreamLimits struct {
	UploadDirCompressedMaxBytes   int64
	UploadDirUncompressedMaxBytes int64
	UploadFileMaxBytes            int64
	UploadMaxEntries              int
	UploadIdleTimeout             time.Duration
	ExportUncompressedMaxBytes    int64
	ExportCompressedMaxBytes      int64
	ExportMaxFileBytes            int64
	ExportMaxEntries              int
	ExportIdleTimeout             time.Duration
}

func (l StreamLimits) withDefaults() StreamLimits {
	if l.UploadDirCompressedMaxBytes <= 0 {
		l.UploadDirCompressedMaxBytes = daemonv1.UploadDirCompressedMaxBytes
	}
	if l.UploadDirUncompressedMaxBytes <= 0 {
		l.UploadDirUncompressedMaxBytes = daemonv1.UploadDirUncompressedMaxBytes
	}
	if l.UploadFileMaxBytes <= 0 {
		l.UploadFileMaxBytes = daemonv1.UploadFileMaxBytes
	}
	if l.UploadMaxEntries <= 0 {
		l.UploadMaxEntries = daemonv1.UploadMaxEntries
	}
	if l.UploadIdleTimeout <= 0 {
		l.UploadIdleTimeout = time.Duration(daemonv1.UploadIdleTimeoutSeconds) * time.Second
	}
	if l.ExportUncompressedMaxBytes <= 0 {
		l.ExportUncompressedMaxBytes = daemonv1.ExportUncompressedMaxBytes
	}
	if l.ExportCompressedMaxBytes <= 0 {
		l.ExportCompressedMaxBytes = daemonv1.ExportCompressedMaxBytes
	}
	if l.ExportMaxFileBytes <= 0 {
		l.ExportMaxFileBytes = daemonv1.ExportMaxFileBytes
	}
	if l.ExportMaxEntries <= 0 {
		l.ExportMaxEntries = daemonv1.ExportMaxEntries
	}
	if l.ExportIdleTimeout <= 0 {
		l.ExportIdleTimeout = time.Duration(daemonv1.ExportIdleTimeoutSeconds) * time.Second
	}
	return l
}

type daemonOpError struct {
	status  int
	code    string
	message string
}

func (e *daemonOpError) Error() string { return e.code + ": " + e.message }

func opErr(status int, code, msg string) *daemonOpError {
	return &daemonOpError{status: status, code: code, message: msg}
}

func randomHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// openNoSymlinkSubroot opens a top-level child directory of workRoot after verifying
// with Lstat that it is a real directory and not a symlink.
func openNoSymlinkSubroot(workRoot *os.Root, name string) (*os.Root, error) {
	info, err := workRoot.Lstat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, opErr(http.StatusNotFound, daemonv1.ErrCodePathNotFound, "target parent directory does not exist")
		}
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "path traverses symlink")
	}
	if !info.IsDir() {
		return nil, opErr(http.StatusConflict, daemonv1.ErrCodeUploadTargetExists, "target parent is not a directory")
	}
	return workRoot.OpenRoot(name)
}

// openNoSymlinkParent walks segs step-by-step from root using Lstat + OpenRoot,
// guaranteeing no intermediate segment is a symlink. Caller owns closing the returned *os.Root
// when closeReturned is true (false when len(segs) == 0 and root itself is returned).
func openNoSymlinkParent(root *os.Root, segs []string) (out *os.Root, closeReturned bool, err error) {
	if len(segs) == 0 {
		return root, false, nil
	}
	cur := root
	owned := false
	for _, seg := range segs {
		info, statErr := cur.Lstat(seg)
		if statErr != nil {
			if owned {
				_ = cur.Close()
			}
			if os.IsNotExist(statErr) {
				return nil, false, opErr(http.StatusNotFound, daemonv1.ErrCodePathNotFound, "target parent directory does not exist")
			}
			return nil, false, statErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if owned {
				_ = cur.Close()
			}
			return nil, false, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "path traverses symlink")
		}
		if !info.IsDir() {
			if owned {
				_ = cur.Close()
			}
			return nil, false, opErr(http.StatusConflict, daemonv1.ErrCodeUploadTargetExists, "target parent is not a directory")
		}
		next, openErr := cur.OpenRoot(seg)
		if owned {
			_ = cur.Close()
		}
		if openErr != nil {
			return nil, false, openErr
		}
		cur = next
		owned = true
	}
	return cur, owned, nil
}

type limitedHashReader struct {
	r     io.Reader
	hash  hash.Hash
	limit int64
	read  int64
	over  bool
}

func newLimitedHashReader(r io.Reader, limit int64) *limitedHashReader {
	return &limitedHashReader{r: r, hash: sha256.New(), limit: limit}
}

func (l *limitedHashReader) Read(p []byte) (int, error) {
	if l.over {
		return 0, opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "upload payload exceeded size limit")
	}
	maxWant := l.limit - l.read + 1
	if int64(len(p)) > maxWant {
		p = p[:maxWant]
	}
	n, err := l.r.Read(p)
	if n > 0 {
		l.read += int64(n)
		if l.read > l.limit {
			l.over = true
			return 0, opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "upload payload exceeded size limit")
		}
		_, _ = l.hash.Write(p[:n])
	}
	return n, err
}

func (l *limitedHashReader) hexSum() string {
	return hex.EncodeToString(l.hash.Sum(nil))
}

type decompressedCapReader struct {
	r     io.Reader
	limit int64
	read  int64
}

func (d *decompressedCapReader) Read(p []byte) (int, error) {
	if d.read >= d.limit {
		// Probe 1 byte to distinguish exact EOF from overflow.
		var probe [1]byte
		n, err := d.r.Read(probe[:])
		if n > 0 {
			return 0, opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "decompressed archive exceeded size limit")
		}
		return 0, err
	}
	rem := d.limit - d.read
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := d.r.Read(p)
	d.read += int64(n)
	return n, err
}

type entryKind uint8

const (
	kindDir entryKind = iota + 1
	kindFile
	kindSymlink
)

// executeDirectoryUpload streams a tar+gzip archive into /work/.staging/<rand>,
// verifies every member and the exact compressed SHA-256, fsyncs, re-checks
// stop/deadline under lock, and atomically publishes without replacing existing targets.
func executeDirectoryUpload(
	session *UploadSession,
	layout Layout,
	target string,
	expectedSHA256 string,
	body io.Reader,
	limits StreamLimits,
) (daemonv1.UploadState, *daemonOpError) {
	workRoot, err := os.OpenRoot(layout.WorkRoot)
	if err != nil {
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to open work root")
	}
	defer workRoot.Close()

	// Resolve target parent strictly inside authorized root without traversing symlinks.
	// target is already validated as /work/workspace or /work/inputs/<subpath>.
	rel := strings.TrimPrefix(target, "/work/")
	segs := strings.Split(rel, "/")
	var (
		destParent *os.Root
		closeDest  bool
		leaf       string
	)
	if len(segs) == 1 && segs[0] == "workspace" {
		destParent = workRoot
		leaf = "workspace"
	} else {
		inputsRoot, rErr := openNoSymlinkSubroot(workRoot, "inputs")
		if rErr != nil {
			return daemonv1.UploadState{}, asOpErr(rErr, http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "inputs root unavailable")
		}
		defer inputsRoot.Close()
		var pErr error
		destParent, closeDest, pErr = openNoSymlinkParent(inputsRoot, segs[1:len(segs)-1])
		if pErr != nil {
			return daemonv1.UploadState{}, asOpErr(pErr, http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "target parent unavailable")
		}
		if closeDest {
			defer destParent.Close()
		}
		leaf = segs[len(segs)-1]
	}

	if _, statErr := destParent.Lstat(leaf); statErr == nil {
		return daemonv1.UploadState{}, opErr(http.StatusConflict, daemonv1.ErrCodeUploadTargetExists, "upload directory target already exists")
	} else if !os.IsNotExist(statErr) {
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to inspect upload target")
	}

	stagingRoot, err := openNoSymlinkSubroot(workRoot, ".staging")
	if err != nil {
		return daemonv1.UploadState{}, asOpErr(err, http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "staging directory unavailable")
	}
	defer stagingRoot.Close()

	randSuffix, err := randomHex(12)
	if err != nil {
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to allocate staging directory")
	}
	stageName := "up-" + randSuffix
	if err := stagingRoot.Mkdir(stageName, 0o750); err != nil {
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to create staging directory")
	}
	committed := false
	defer func() {
		if !committed {
			_ = stagingRoot.RemoveAll(stageName)
		}
	}()

	stageRoot, err := stagingRoot.OpenRoot(stageName)
	if err != nil {
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to open staging directory")
	}
	stageClosed := false
	closeStage := func() {
		if !stageClosed {
			_ = stageRoot.Close()
			stageClosed = true
		}
	}
	defer closeStage()

	compressedRdr := newLimitedHashReader(body, limits.UploadDirCompressedMaxBytes)
	// Pass a *bufio.Reader (which implements io.ByteReader) to gzip.NewReader so
	// compress/gzip does not wrap compressedRdr in a private hidden buffer that
	// could silently swallow trailing bytes after the gzip trailer.
	compressedBuf := bufio.NewReaderSize(compressedRdr, 32*1024)
	gz, err := gzip.NewReader(compressedBuf)
	if err != nil {
		return daemonv1.UploadState{}, classifyUploadStreamErr(session, err, daemonv1.ErrCodeArchiveInvalid, "invalid gzip stream")
	}
	gz.Multistream(false)

	// Cap total decompressed stream bytes (headers + PAX metadata + content + tar EOF padding)
	// to defeat header-only and trailing-zero gzip bombs.
	metadataOverhead := int64(limits.UploadMaxEntries)*4096 + (4 << 20)
	if metadataOverhead > 64<<20 {
		metadataOverhead = 64 << 20
	}
	decompRdr := &decompressedCapReader{
		r:     gz,
		limit: limits.UploadDirUncompressedMaxBytes + metadataOverhead,
	}
	tr := tar.NewReader(decompRdr)

	explicitEntries := make(map[string]entryKind)
	implicitDirs := make(map[string]struct{})
	regularFiles := make(map[string]struct{})
	symlinks := make(map[string]string)
	createdDirs := make([]string, 0, 16)
	var buf transferBuffer
	var (
		uncompressedBytes int64
		entryCount        int
		createdObjects    int
		sawRootDot        bool
	)

	for {
		if session.OpCtx.Err() != nil {
			return daemonv1.UploadState{}, classifyUploadCancelErr(session)
		}
		hdr, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			return daemonv1.UploadState{}, classifyUploadStreamErr(session, nextErr, daemonv1.ErrCodeArchiveInvalid, "invalid tar archive")
		}

		normPath, isRootDot, pathErr := normalizeTarMemberPath(hdr.Name, hdr.Typeflag == tar.TypeDir)
		if pathErr != nil {
			return daemonv1.UploadState{}, pathErr
		}
		if isRootDot {
			if sawRootDot {
				return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "duplicate root entry in archive")
			}
			sawRootDot = true
			continue
		}

		if _, dup := explicitEntries[normPath]; dup {
			return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "duplicate archive entry")
		}
		if entryCount+1 > limits.UploadMaxEntries {
			return daemonv1.UploadState{}, opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "archive entry count exceeded limit")
		}

		segs := strings.Split(normPath, "/")
		if err := ensureStageParents(stageRoot, segs[:len(segs)-1], explicitEntries, implicitDirs, &createdDirs, &createdObjects, limits.UploadMaxEntries); err != nil {
			return daemonv1.UploadState{}, err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			perm := sanitizeDirMode(hdr.Mode)
			if _, wasImplicit := implicitDirs[normPath]; wasImplicit {
				if err := stageRoot.Chmod(normPath, perm); err != nil {
					return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "failed to set directory permissions")
				}
				delete(implicitDirs, normPath)
			} else {
				if createdObjects+1 > limits.UploadMaxEntries {
					return daemonv1.UploadState{}, opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "archive created object count exceeded limit")
				}
				if err := stageRoot.Mkdir(normPath, perm); err != nil {
					return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "failed to create staged directory")
				}
				createdDirs = append(createdDirs, normPath)
				createdObjects++
			}
			explicitEntries[normPath] = kindDir
			entryCount++

		case tar.TypeReg, tar.TypeRegA:
			if _, isDir := implicitDirs[normPath]; isDir {
				return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "file entry conflicts with directory")
			}
			if createdObjects+1 > limits.UploadMaxEntries {
				return daemonv1.UploadState{}, opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "archive created object count exceeded limit")
			}
			if hdr.Size < 0 {
				return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "negative file size in archive")
			}
			if hdr.Size > limits.UploadFileMaxBytes {
				return daemonv1.UploadState{}, opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "archive file exceeded single-file limit")
			}
			if uncompressedBytes+hdr.Size > limits.UploadDirUncompressedMaxBytes {
				return daemonv1.UploadState{}, opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "archive uncompressed size exceeded limit")
			}
			perm := sanitizeFileMode(hdr.Mode)
			f, fErr := stageRoot.OpenFile(normPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if fErr != nil {
				return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "failed to create staged file")
			}
			n, copyErr := buf.copyWithCancel(session.OpCtx, f, tr, hdr.Size)
			if copyErr != nil {
				_ = f.Close()
				return daemonv1.UploadState{}, classifyUploadStreamErr(session, copyErr, daemonv1.ErrCodeArchiveInvalid, "failed to extract archive file")
			}
			if n != hdr.Size {
				_ = f.Close()
				return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "truncated archive file entry")
			}
			if chErr := f.Chmod(perm); chErr != nil {
				_ = f.Close()
				return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to set file mode")
			}
			if syncErr := f.Sync(); syncErr != nil {
				_ = f.Close()
				return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to sync staged file")
			}
			if closeErr := f.Close(); closeErr != nil {
				_ = f.Close()
				return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to close staged file")
			}
			explicitEntries[normPath] = kindFile
			regularFiles[normPath] = struct{}{}
			uncompressedBytes += n
			entryCount++
			createdObjects++

		case tar.TypeSymlink:
			if _, isDir := implicitDirs[normPath]; isDir {
				return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "symlink entry conflicts with directory")
			}
			if createdObjects+1 > limits.UploadMaxEntries {
				return daemonv1.UploadState{}, opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "archive created object count exceeded limit")
			}
			// Reject immediate escapes before creating the symlink on disk; post-loop
			// verifyArchiveSymlinks also re-checks all links after forward targets arrive.
			if _, err := resolvePathInTree(path.Dir(normPath), hdr.Linkname, nil, func(rel string) (string, bool, *daemonOpError) {
				v, ok := symlinks[rel]
				return v, ok, nil
			}); err != nil {
				return daemonv1.UploadState{}, err
			}
			if err := stageRoot.Symlink(hdr.Linkname, normPath); err != nil {
				return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "failed to create staged symlink")
			}
			explicitEntries[normPath] = kindSymlink
			symlinks[normPath] = hdr.Linkname
			entryCount++
			createdObjects++

		case tar.TypeLink:
			if _, isDir := implicitDirs[normPath]; isDir {
				return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "hardlink entry conflicts with directory")
			}
			if createdObjects+1 > limits.UploadMaxEntries {
				return daemonv1.UploadState{}, opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "archive created object count exceeded limit")
			}
			targetNorm, isDot, linkErr := normalizeTarMemberPath(hdr.Linkname, false)
			if linkErr != nil || isDot {
				return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "invalid hardlink target in archive")
			}
			if _, ok := regularFiles[targetNorm]; !ok {
				return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "hardlink must target a previously extracted regular file")
			}
			info, statErr := stageRoot.Lstat(targetNorm)
			if statErr != nil || !info.Mode().IsRegular() {
				return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "hardlink target is not a regular file")
			}
			if err := stageRoot.Link(targetNorm, normPath); err != nil {
				return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "failed to create staged hardlink")
			}
			explicitEntries[normPath] = kindFile
			regularFiles[normPath] = struct{}{}
			entryCount++
			createdObjects++

		default:
			return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeUnsupportedFileType, "archive contains unsupported file type")
		}
	}

	// Resolve every symlink component-by-component (expanding intermediate symlinks
	// BEFORE processing any subsequent "..") to guarantee zero root escape.
	if err := verifyArchiveSymlinks(symlinks); err != nil {
		return daemonv1.UploadState{}, err
	}

	// Drain trailing zero-padding inside the gzip stream (verifying gzip CRC32 + ISIZE)
	// and reject any non-zero trailing payload or excessive padding.
	if err := drainTarZeroPadding(session, decompRdr); err != nil {
		return daemonv1.UploadState{}, err
	}
	if err := gz.Close(); err != nil {
		return daemonv1.UploadState{}, classifyUploadStreamErr(session, err, daemonv1.ErrCodeArchiveInvalid, "gzip integrity verification failed")
	}

	// Reject any trailing bytes after the gzip trailer (both buffered in
	// compressedBuf and unread on the wire).
	if _, terr := compressedBuf.ReadByte(); terr == nil {
		return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "unexpected trailing data after gzip archive")
	} else if !errors.Is(terr, io.EOF) {
		return daemonv1.UploadState{}, classifyUploadStreamErr(session, terr, daemonv1.ErrCodeArchiveInvalid, "upload stream verification failed")
	}

	if compressedRdr.hexSum() != expectedSHA256 {
		return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeDigestMismatch, "upload content SHA-256 mismatch")
	}

	// Fsync staged directories bottom-up before atomic publish.
	for i := len(createdDirs) - 1; i >= 0; i-- {
		if err := syncDirRoot(stageRoot, createdDirs[i]); err != nil {
			return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to sync staged directory")
		}
	}
	if err := syncDirRoot(stageRoot, "."); err != nil {
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to sync staging root")
	}
	closeStage()

	// Commit linearization point: re-check stop/deadline under lock right before rename.
	if errResp, code := session.CanCommit(); errResp != nil {
		return daemonv1.UploadState{}, opErr(code, errResp.Code, errResp.Message)
	}

	if err := renameDirNoReplace(stagingRoot, stageName, destParent, leaf); err != nil {
		if os.IsExist(err) {
			return daemonv1.UploadState{}, opErr(http.StatusConflict, daemonv1.ErrCodeUploadTargetExists, "upload directory target already exists")
		}
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to publish staged directory")
	}
	committed = true
	_ = syncDirRoot(destParent, ".")
	_ = syncDirRoot(stagingRoot, ".")

	// Rename succeeded on disk: unconditionally record committed state.
	return session.Commit(compressedRdr.read, uncompressedBytes, entryCount), nil
}

// executeFileUpload streams a single file to a same-directory temp file, verifies
// SHA-256, preserves executable permission on existing files, fsyncs, re-checks
// stop/deadline, and atomically replaces the target.
func executeFileUpload(
	session *UploadSession,
	layout Layout,
	target string,
	expectedSHA256 string,
	body io.Reader,
	limits StreamLimits,
) (daemonv1.UploadState, *daemonOpError) {
	workRoot, err := os.OpenRoot(layout.WorkRoot)
	if err != nil {
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to open work root")
	}
	defer workRoot.Close()

	rel := strings.TrimPrefix(target, "/work/")
	segs := strings.Split(rel, "/")
	subRoot, err := openNoSymlinkSubroot(workRoot, segs[0])
	if err != nil {
		return daemonv1.UploadState{}, asOpErr(err, http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "authorized root unavailable")
	}
	defer subRoot.Close()

	parentRoot, closeParent, err := openNoSymlinkParent(subRoot, segs[1:len(segs)-1])
	if err != nil {
		return daemonv1.UploadState{}, asOpErr(err, http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "target parent unavailable")
	}
	if closeParent {
		defer parentRoot.Close()
	}
	leaf := segs[len(segs)-1]

	perm := os.FileMode(0o644)
	if info, statErr := parentRoot.Lstat(leaf); statErr == nil {
		if info.IsDir() {
			return daemonv1.UploadState{}, opErr(http.StatusConflict, daemonv1.ErrCodeUploadTargetExists, "file upload target is an existing directory")
		}
		if info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			perm = 0o755
		}
	} else if !os.IsNotExist(statErr) {
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to inspect upload target")
	}

	randSuffix, err := randomHex(12)
	if err != nil {
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to allocate temporary file")
	}
	tmpName := ".ap-upload-" + randSuffix + ".tmp"
	f, err := parentRoot.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to create temporary file")
	}
	committed := false
	defer func() {
		if !committed {
			_ = parentRoot.Remove(tmpName)
		}
	}()

	compressedRdr := newLimitedHashReader(body, limits.UploadFileMaxBytes)
	var buf transferBuffer
	n, copyErr := buf.copyWithCancel(session.OpCtx, f, compressedRdr, -1)
	if copyErr != nil {
		_ = f.Close()
		return daemonv1.UploadState{}, classifyUploadStreamErr(session, copyErr, daemonv1.ErrCodeDigestMismatch, "upload stream interrupted")
	}
	if compressedRdr.hexSum() != expectedSHA256 {
		_ = f.Close()
		return daemonv1.UploadState{}, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeDigestMismatch, "upload content SHA-256 mismatch")
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to set file permissions")
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to sync uploaded file")
	}
	if err := f.Close(); err != nil {
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to close uploaded file")
	}

	// Commit linearization point: re-check stop/deadline under lock right before rename.
	if errResp, code := session.CanCommit(); errResp != nil {
		return daemonv1.UploadState{}, opErr(code, errResp.Code, errResp.Message)
	}
	if err := parentRoot.Rename(tmpName, leaf); err != nil {
		if info, sErr := parentRoot.Lstat(leaf); sErr == nil && info.IsDir() {
			return daemonv1.UploadState{}, opErr(http.StatusConflict, daemonv1.ErrCodeUploadTargetExists, "file upload target is an existing directory")
		}
		return daemonv1.UploadState{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to publish uploaded file")
	}
	committed = true
	_ = syncDirRoot(parentRoot, ".")

	return session.Commit(n, n, 1), nil
}

func normalizeTarMemberPath(raw string, isDir bool) (norm string, isRootDot bool, err *daemonOpError) {
	if raw == "" || !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) || strings.ContainsRune(raw, '\\') {
		return "", false, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "invalid path in archive")
	}
	if strings.HasPrefix(raw, "/") {
		return "", false, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "absolute path in archive is forbidden")
	}
	p := raw
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
		if p == "" {
			if isDir {
				return "", true, nil
			}
			return "", false, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "root dot entry must be a directory")
		}
	}
	if p == "." {
		if isDir {
			return "", true, nil
		}
		return "", false, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "root dot entry must be a directory")
	}
	if isDir && strings.HasSuffix(p, "/") {
		p = strings.TrimSuffix(p, "/")
	}
	if p == "" || strings.HasSuffix(p, "/") || strings.Contains(p, "//") {
		return "", false, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "malformed path in archive")
	}
	if len(p) > daemonv1.UploadMaxPathBytes {
		return "", false, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "archive path exceeds 1024 bytes")
	}
	segs := strings.Split(p, "/")
	if len(segs) > daemonv1.UploadMaxDepth {
		return "", false, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "archive path exceeds depth limit")
	}
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return "", false, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "archive path contains traversal segment")
		}
	}
	return p, false, nil
}

func ensureStageParents(stageRoot *os.Root, parentSegs []string, explicit map[string]entryKind, implicit map[string]struct{}, createdDirs *[]string, createdObjects *int, maxObjects int) *daemonOpError {
	cur := ""
	for _, seg := range parentSegs {
		if cur == "" {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		if kind, ok := explicit[cur]; ok {
			if kind != kindDir {
				return opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "archive member traverses non-directory entry")
			}
			continue
		}
		if _, ok := implicit[cur]; ok {
			continue
		}
		if *createdObjects+1 > maxObjects {
			return opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "archive created object count exceeded limit")
		}
		if err := stageRoot.Mkdir(cur, 0o755); err != nil {
			return opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "failed to create parent directory in staging")
		}
		implicit[cur] = struct{}{}
		*createdDirs = append(*createdDirs, cur)
		*createdObjects++
	}
	return nil
}

const (
	maxSymlinkHops       = 40
	maxPendingComponents = 512
)

func validateSymlinkSyntax(linkTarget string) *daemonOpError {
	if linkTarget == "" || !utf8.ValidString(linkTarget) || strings.ContainsRune(linkTarget, 0) || strings.ContainsRune(linkTarget, '\\') {
		return opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "invalid symlink target")
	}
	if strings.HasPrefix(linkTarget, "/") {
		return opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "absolute symlink target is forbidden")
	}
	if len(linkTarget) > daemonv1.UploadMaxPathBytes {
		return opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "symlink target too long")
	}
	return nil
}

// resolvePathInTree faithfully resolves linkTarget relative to startDir inside
// scopeSegs component-by-component, expanding every intermediate symlink BEFORE
// applying any subsequent ".." segment (matching real POSIX kernel semantics).
// lookupSymlink inspects a confined relative path (never leaving the authorized root).
func resolvePathInTree(
	startDir string,
	linkTarget string,
	scopeSegs []string,
	lookupSymlink func(relPath string) (target string, isSymlink bool, opErr *daemonOpError),
) (string, *daemonOpError) {
	if err := validateSymlinkSyntax(linkTarget); err != nil {
		return "", err
	}
	var cur []string
	if startDir != "" && startDir != "." {
		cur = append(cur, strings.Split(startDir, "/")...)
	}
	minDepth := len(scopeSegs)
	if len(cur) < minDepth {
		return "", opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "symlink base outside allowed scope")
	}
	for i := range scopeSegs {
		if cur[i] != scopeSegs[i] {
			return "", opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "symlink base outside allowed scope")
		}
	}

	pending := strings.Split(linkTarget, "/")
	hops := 0
	for len(pending) > 0 {
		seg := pending[0]
		pending = pending[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(cur) <= minDepth {
				return "", opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "symlink target escapes allowed root")
			}
			cur = cur[:len(cur)-1]
			continue
		}
		cur = append(cur, seg)
		if len(cur) > daemonv1.UploadMaxDepth*2 {
			return "", opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "symlink resolution depth exceeded")
		}
		curPath := strings.Join(cur, "/")
		nextTarget, isSym, lErr := lookupSymlink(curPath)
		if lErr != nil {
			return "", lErr
		}
		if !isSym {
			continue
		}
		hops++
		if hops > maxSymlinkHops {
			return "", opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "symlink loop or indirection limit exceeded")
		}
		if err := validateSymlinkSyntax(nextTarget); err != nil {
			return "", err
		}
		// Symlink resolves relative to its own parent directory.
		cur = cur[:len(cur)-1]
		expanded := strings.Split(nextTarget, "/")
		if len(expanded)+len(pending) > maxPendingComponents {
			return "", opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "symlink expansion limit exceeded")
		}
		pending = append(expanded, pending...)
	}

	if len(cur) < minDepth {
		return "", opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "symlink target escapes allowed root")
	}
	for i := range scopeSegs {
		if cur[i] != scopeSegs[i] {
			return "", opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "symlink target escapes allowed root")
		}
	}
	return strings.Join(cur, "/"), nil
}

func verifyArchiveSymlinks(symlinks map[string]string) *daemonOpError {
	lookup := func(relPath string) (string, bool, *daemonOpError) {
		t, ok := symlinks[relPath]
		return t, ok, nil
	}
	for linkPath, target := range symlinks {
		if _, err := resolvePathInTree(path.Dir(linkPath), target, nil, lookup); err != nil {
			return err
		}
	}
	return nil
}

// lookupSymlinkInWorkRoot inspects a single relative path inside workRoot using
// os.Root (never accessing outside workRoot, never allowing .staging). It inspects
// even unselected/excluded/pruned symlinks on disk so an exported symlink cannot
// bounce through an excluded symlink to escape the export root.
func lookupSymlinkInWorkRoot(workRoot *os.Root, relPath string) (string, bool, *daemonOpError) {
	if relPath == "" {
		return "", false, nil
	}
	segs := strings.Split(relPath, "/")
	switch segs[0] {
	case "workspace", "outputs", "inputs":
	default:
		return "", false, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "symlink target enters forbidden root")
	}
	info, err := workRoot.Lstat(relPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "symlink target cannot be verified inside root")
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return "", false, nil
	}
	target, rErr := workRoot.Readlink(relPath)
	if rErr != nil {
		return "", false, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "failed to read symlink target")
	}
	return target, true, nil
}

func drainTarZeroPadding(session *UploadSession, r io.Reader) *daemonOpError {
	const maxZeroPadding = 1 << 20
	var (
		buf   [4096]byte
		total int64
	)
	for {
		if session.OpCtx.Err() != nil {
			return classifyUploadCancelErr(session)
		}
		n, err := r.Read(buf[:])
		if n > 0 {
			total += int64(n)
			if total > maxZeroPadding {
				return opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "excessive trailing tar padding")
			}
			for _, b := range buf[:n] {
				if b != 0 {
					return opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "unexpected non-zero trailing data in tar stream")
				}
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return classifyUploadStreamErr(session, err, daemonv1.ErrCodeArchiveInvalid, "invalid gzip trailer")
		}
	}
}

// Each transfer processes its files sequentially. Never share their contents across requests.
type transferBuffer []byte

func (buf *transferBuffer) copyWithCancel(ctx context.Context, dst io.Writer, src io.Reader, exact int64) (int64, error) {
	if *buf == nil && exact != 0 {
		*buf = make([]byte, 32*1024)
	}
	var written int64
	for {
		if ctx.Err() != nil {
			return written, ctx.Err()
		}
		chunk := *buf
		if exact >= 0 {
			rem := exact - written
			if rem <= 0 {
				return written, nil
			}
			if int64(len(chunk)) > rem {
				chunk = chunk[:rem]
			}
		}
		nr, rErr := src.Read(chunk)
		if nr > 0 {
			nw, wErr := dst.Write(chunk[:nr])
			written += int64(nw)
			if wErr != nil {
				return written, wErr
			}
			if nw != nr {
				return written, io.ErrShortWrite
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				return written, nil
			}
			return written, rErr
		}
	}
}

func sanitizeFileMode(mode int64) os.FileMode {
	return (os.FileMode(mode) & 0o755) | 0o600
}

func sanitizeDirMode(mode int64) os.FileMode {
	return (os.FileMode(mode) & 0o755) | 0o700
}

func asOpErr(err error, status int, code, fallback string) *daemonOpError {
	var oe *daemonOpError
	if errors.As(err, &oe) {
		return oe
	}
	return opErr(status, code, fallback)
}

func classifyUploadCancelErr(session *UploadSession) *daemonOpError {
	if errResp, code := session.CanCommit(); errResp != nil {
		return opErr(code, errResp.Code, errResp.Message)
	}
	return opErr(http.StatusRequestTimeout, daemonv1.ErrCodeUploadDeadlineExceeded, "upload canceled or timed out")
}

func classifyUploadStreamErr(session *UploadSession, err error, defaultCode, defaultMsg string) *daemonOpError {
	var oe *daemonOpError
	if errors.As(err, &oe) {
		return oe
	}
	if session.OpCtx.Err() != nil || !session.sm.Now().Before(session.UploadDeadlineAt) || isTimeoutErr(err) {
		if errResp, code := session.CanCommit(); errResp != nil {
			return opErr(code, errResp.Code, errResp.Message)
		}
		return opErr(http.StatusRequestTimeout, daemonv1.ErrCodeUploadDeadlineExceeded, "upload timed out before completion")
	}
	return opErr(http.StatusUnprocessableEntity, defaultCode, defaultMsg)
}

func isTimeoutErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var te interface{ Timeout() bool }
	return errors.As(err, &te) && te.Timeout()
}

// ---- Export preflight & multipart/mixed streaming ----

type exportEntry struct {
	relPath    string
	kind       string
	size       int64
	mode       os.FileMode
	linkTarget string
}

type exportMatcher struct {
	singleNames map[string]struct{}
	prefixes    []string
}

func newExportMatcher(excludes []string) exportMatcher {
	m := exportMatcher{singleNames: make(map[string]struct{})}
	for _, ex := range excludes {
		if strings.Contains(ex, "/") {
			m.prefixes = append(m.prefixes, ex)
		} else {
			m.singleNames[ex] = struct{}{}
		}
	}
	return m
}

func (m exportMatcher) excluded(relPath, baseName string) bool {
	if _, ok := m.singleNames[baseName]; ok {
		return true
	}
	for _, p := range m.prefixes {
		if relPath == p || strings.HasPrefix(relPath, p+"/") {
			return true
		}
	}
	return false
}

const exportReadDirBatchSize = 256

// planExport performs bounded metadata preflight before committing HTTP 200 headers.
// It uses batched ReadDir, avoids rescanning overlapping directories, resolves symlinks
// component-by-component inside the confined workRoot (including unselected/pruned
// intermediate links), validates UTF-8/filename safety, and runs ONE global UTF-8 sort.
func planExport(ctx context.Context, workRoot *os.Root, req daemonv1.ExportRequest, limits StreamLimits) ([]exportEntry, *daemonOpError) {
	matcher := newExportMatcher(req.Exclude)
	seen := make(map[string]exportEntry)
	walkedDirs := make(map[string]struct{})
	var totalUncompressed int64

	lookupWorkLink := func(relPath string) (string, bool, *daemonOpError) {
		return lookupSymlinkInWorkRoot(workRoot, relPath)
	}

	addEntry := func(e exportEntry) *daemonOpError {
		if _, exists := seen[e.relPath]; exists {
			return nil
		}
		if len(seen)+1 > limits.ExportMaxEntries {
			return opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "export entry count exceeded limit")
		}
		if e.kind == daemonv1.ExportEntryKindFile {
			if e.size > limits.ExportMaxFileBytes {
				return opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "export file exceeded single-file limit")
			}
			if totalUncompressed+e.size > limits.ExportUncompressedMaxBytes {
				return opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "export uncompressed size exceeded limit")
			}
			totalUncompressed += e.size
		}
		seen[e.relPath] = e
		return nil
	}

	var walkDir func(dirRoot *os.Root, dirRel string, scopeSegs []string, depth int) *daemonOpError
	walkDir = func(dirRoot *os.Root, dirRel string, scopeSegs []string, depth int) *daemonOpError {
		if ctx.Err() != nil {
			return opErr(http.StatusConflict, daemonv1.ErrCodeStopping, "export canceled or deadline exceeded")
		}
		if _, done := walkedDirs[dirRel]; done {
			return nil
		}
		walkedDirs[dirRel] = struct{}{}
		if depth > daemonv1.UploadMaxDepth {
			return opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "export directory depth exceeded limit")
		}
		f, err := dirRoot.Open(".")
		if err != nil {
			return opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to read export directory")
		}
		defer f.Close()

		var subdirs []string
		for {
			if ctx.Err() != nil {
				return opErr(http.StatusConflict, daemonv1.ErrCodeStopping, "export canceled or deadline exceeded")
			}
			batch, readErr := f.ReadDir(exportReadDirBatchSize)
			for _, de := range batch {
				if ctx.Err() != nil {
					return opErr(http.StatusConflict, daemonv1.ErrCodeStopping, "export canceled or deadline exceeded")
				}
				name := de.Name()
				if name == "" || name == "." || name == ".." || !utf8.ValidString(name) || strings.ContainsRune(name, 0) || strings.ContainsRune(name, '\\') {
					return opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "export encountered invalid filename")
				}
				childRel := dirRel + "/" + name
				if len(childRel) > daemonv1.UploadMaxPathBytes {
					return opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeArchiveInvalid, "export path exceeds maximum length")
				}
				// Prune excluded files and directories BEFORE inspecting/entering them.
				if matcher.excluded(childRel, name) {
					continue
				}
				info, statErr := dirRoot.Lstat(name)
				if statErr != nil {
					if os.IsNotExist(statErr) {
						return opErr(http.StatusNotFound, daemonv1.ErrCodePathNotFound, "export path disappeared during preflight")
					}
					return opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to stat export entry")
				}
				mode := info.Mode()
				switch {
				case mode&os.ModeSymlink != 0:
					linkTarget, linkErr := dirRoot.Readlink(name)
					if linkErr != nil {
						return opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "failed to read symlink")
					}
					if _, err := resolvePathInTree(dirRel, linkTarget, scopeSegs, lookupWorkLink); err != nil {
						return err
					}
					if err := addEntry(exportEntry{
						relPath:    childRel,
						kind:       daemonv1.ExportEntryKindSymlink,
						mode:       0o777,
						linkTarget: linkTarget,
					}); err != nil {
						return err
					}
				case mode.IsDir():
					if err := addEntry(exportEntry{
						relPath: childRel,
						kind:    daemonv1.ExportEntryKindDirectory,
						mode:    mode.Perm(),
					}); err != nil {
						return err
					}
					subdirs = append(subdirs, name)
				case mode.IsRegular():
					if err := addEntry(exportEntry{
						relPath: childRel,
						kind:    daemonv1.ExportEntryKindFile,
						size:    info.Size(),
						mode:    mode.Perm(),
					}); err != nil {
						return err
					}
				default:
					return opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeUnsupportedFileType, "export encountered unsupported special file")
				}
			}
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				return opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to list export directory")
			}
		}
		// Close directory handle before recursing to keep open fd count bounded by depth.
		_ = f.Close()

		for _, name := range subdirs {
			childRel := dirRel + "/" + name
			if _, done := walkedDirs[childRel]; done {
				continue
			}
			subDir, openErr := dirRoot.OpenRoot(name)
			if openErr != nil {
				return opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to open export subdirectory")
			}
			wErr := walkDir(subDir, childRel, scopeSegs, depth+1)
			_ = subDir.Close()
			if wErr != nil {
				return wErr
			}
		}
		return nil
	}

	// Deduplicate requested paths and sort ancestors before descendants so overlapping
	// directory roots are scanned once (while still verifying every requested path exists).
	uniquePaths := make([]string, 0, len(req.Paths))
	seenReq := make(map[string]struct{}, len(req.Paths))
	for _, p := range req.Paths {
		if _, dup := seenReq[p]; !dup {
			seenReq[p] = struct{}{}
			uniquePaths = append(uniquePaths, p)
		}
	}
	slices.SortFunc(uniquePaths, func(a, b string) int {
		if len(a) != len(b) {
			return len(a) - len(b)
		}
		return strings.Compare(a, b)
	})

	for _, reqPath := range uniquePaths {
		if ctx.Err() != nil {
			return nil, opErr(http.StatusConflict, daemonv1.ErrCodeStopping, "export canceled or deadline exceeded")
		}
		segs := strings.Split(reqPath, "/")
		parentRoot, closeParent, err := openExportParent(workRoot, segs[:len(segs)-1])
		if err != nil {
			return nil, err
		}
		leaf := segs[len(segs)-1]
		info, statErr := parentRoot.Lstat(leaf)
		if statErr != nil {
			if closeParent {
				_ = parentRoot.Close()
			}
			if os.IsNotExist(statErr) {
				return nil, opErr(http.StatusNotFound, daemonv1.ErrCodePathNotFound, "requested export path does not exist")
			}
			return nil, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to inspect export path")
		}
		if isPathExcluded(matcher, reqPath) {
			if closeParent {
				_ = parentRoot.Close()
			}
			continue
		}

		mode := info.Mode()
		switch {
		case mode&os.ModeSymlink != 0:
			// Ancestor paths are sorted first; if an ancestor directory export already
			// validated and recorded this symlink under the broader ancestor scope, skip
			// re-evaluating it under the narrower leaf scope (and close parentRoot).
			if _, alreadySeen := seen[reqPath]; alreadySeen {
				if closeParent {
					_ = parentRoot.Close()
				}
				continue
			}
			linkTarget, linkErr := parentRoot.Readlink(leaf)
			if closeParent {
				_ = parentRoot.Close()
			}
			if linkErr != nil {
				return nil, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "failed to read symlink")
			}
			scopeRoot := path.Dir(reqPath)
			if scopeRoot == "." {
				scopeRoot = segs[0]
			}
			if _, err := resolvePathInTree(path.Dir(reqPath), linkTarget, strings.Split(scopeRoot, "/"), lookupWorkLink); err != nil {
				return nil, err
			}
			if err := addEntry(exportEntry{
				relPath:    reqPath,
				kind:       daemonv1.ExportEntryKindSymlink,
				mode:       0o777,
				linkTarget: linkTarget,
			}); err != nil {
				return nil, err
			}
		case mode.IsDir():
			if _, alreadyWalked := walkedDirs[reqPath]; alreadyWalked {
				if closeParent {
					_ = parentRoot.Close()
				}
				continue
			}
			subDir, openErr := parentRoot.OpenRoot(leaf)
			if closeParent {
				_ = parentRoot.Close()
			}
			if openErr != nil {
				return nil, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to open export directory")
			}
			if err := addEntry(exportEntry{
				relPath: reqPath,
				kind:    daemonv1.ExportEntryKindDirectory,
				mode:    mode.Perm(),
			}); err != nil {
				_ = subDir.Close()
				return nil, err
			}
			wErr := walkDir(subDir, reqPath, segs, len(segs))
			_ = subDir.Close()
			if wErr != nil {
				return nil, wErr
			}
		case mode.IsRegular():
			if closeParent {
				_ = parentRoot.Close()
			}
			if err := addEntry(exportEntry{
				relPath: reqPath,
				kind:    daemonv1.ExportEntryKindFile,
				size:    info.Size(),
				mode:    mode.Perm(),
			}); err != nil {
				return nil, err
			}
		default:
			if closeParent {
				_ = parentRoot.Close()
			}
			return nil, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeUnsupportedFileType, "requested export path is an unsupported special file")
		}
	}

	out := make([]exportEntry, 0, len(seen))
	for _, e := range seen {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b exportEntry) int {
		return strings.Compare(a.relPath, b.relPath)
	})
	return out, nil
}

func openExportParent(workRoot *os.Root, segs []string) (*os.Root, bool, *daemonOpError) {
	if len(segs) == 0 {
		return workRoot, false, nil
	}
	cur := workRoot
	owned := false
	for _, seg := range segs {
		info, err := cur.Lstat(seg)
		if err != nil {
			if owned {
				_ = cur.Close()
			}
			if os.IsNotExist(err) {
				return nil, false, opErr(http.StatusNotFound, daemonv1.ErrCodePathNotFound, "requested export path does not exist")
			}
			return nil, false, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to inspect export path")
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if owned {
				_ = cur.Close()
			}
			return nil, false, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeSymlinkEscapesRoot, "export path traverses symlink")
		}
		if !info.IsDir() {
			if owned {
				_ = cur.Close()
			}
			return nil, false, opErr(http.StatusNotFound, daemonv1.ErrCodePathNotFound, "requested export path does not exist")
		}
		next, openErr := cur.OpenRoot(seg)
		if owned {
			_ = cur.Close()
		}
		if openErr != nil {
			return nil, false, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to open export path")
		}
		cur = next
		owned = true
	}
	return cur, owned, nil
}

func isPathExcluded(m exportMatcher, relPath string) bool {
	segs := strings.Split(relPath, "/")
	cur := ""
	for _, seg := range segs {
		if cur == "" {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		if m.excluded(cur, seg) {
			return true
		}
	}
	return false
}

type countingHashWriter struct {
	w       io.Writer
	hash    hash.Hash
	limit   int64
	written int64
}

func (c *countingHashWriter) Write(p []byte) (int, error) {
	if c.written+int64(len(p)) > c.limit {
		return 0, opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "export compressed archive exceeded limit")
	}
	n, err := c.w.Write(p)
	if n > 0 {
		c.written += int64(n)
		_, _ = c.hash.Write(p[:n])
	}
	return n, err
}

// streamExport commits HTTP 200 headers and streams Part 1 (tar+gzip archive)
// followed by Part 2 (completion manifest JSON) and the closing boundary.
// Any error returned by streamExport happens AFTER headers were committed: caller
// MUST abort the connection (panic(http.ErrAbortHandler)) without emitting a fake trailer.
func streamExport(
	ctx context.Context,
	w http.ResponseWriter,
	out io.Writer,
	workRoot *os.Root,
	entries []exportEntry,
	sandboxID, podUID string,
	exportedAt time.Time,
	limits StreamLimits,
) error {
	randBoundary, err := randomHex(12)
	if err != nil {
		return err
	}
	boundary := "ap-export-" + randBoundary

	w.Header().Set("Content-Type", "multipart/mixed; boundary="+boundary)
	w.Header().Set(daemonv1.HeaderExportFormat, daemonv1.ExportHeaderFormatV1)
	w.Header().Set(daemonv1.HeaderSource, daemonv1.SourceSandbox)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	mw := multipart.NewWriter(out)
	if err := mw.SetBoundary(boundary); err != nil {
		return err
	}

	part1Hdr := make(textproto.MIMEHeader)
	part1Hdr.Set("Content-Disposition", `attachment; name="archive"; filename="export.tar.gz"`)
	part1Hdr.Set("Content-Type", daemonv1.ContentTypeGzip)
	part1, err := mw.CreatePart(part1Hdr)
	if err != nil {
		return err
	}

	chw := &countingHashWriter{
		w:     part1,
		hash:  sha256.New(),
		limit: limits.ExportCompressedMaxBytes,
	}
	gw := gzip.NewWriter(chw)
	tw := tar.NewWriter(gw)

	manifestEntries := make([]daemonv1.ExportManifestEntry, 0, len(entries))
	var buf transferBuffer
	var actualUncompressed int64

	for _, e := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch e.kind {
		case daemonv1.ExportEntryKindDirectory:
			if err := tw.WriteHeader(&tar.Header{
				Name:     e.relPath,
				Typeflag: tar.TypeDir,
				Mode:     int64(e.mode.Perm()),
				ModTime:  exportedAt.UTC(),
			}); err != nil {
				return err
			}
			manifestEntries = append(manifestEntries, daemonv1.ExportManifestEntry{
				Path: e.relPath,
				Kind: daemonv1.ExportEntryKindDirectory,
				Size: 0,
				Mode: fmt.Sprintf("%04o", e.mode.Perm()),
			})

		case daemonv1.ExportEntryKindSymlink:
			if err := tw.WriteHeader(&tar.Header{
				Name:     e.relPath,
				Typeflag: tar.TypeSymlink,
				Linkname: e.linkTarget,
				Mode:     0o777,
				ModTime:  exportedAt.UTC(),
			}); err != nil {
				return err
			}
			lt := e.linkTarget
			manifestEntries = append(manifestEntries, daemonv1.ExportManifestEntry{
				Path:       e.relPath,
				Kind:       daemonv1.ExportEntryKindSymlink,
				Size:       0,
				Mode:       "0777",
				LinkTarget: &lt,
			})

		case daemonv1.ExportEntryKindFile:
			f, info, openErr := openRegularFileNoSymlink(workRoot, e.relPath)
			if openErr != nil {
				return openErr
			}
			size := info.Size()
			if size > limits.ExportMaxFileBytes || actualUncompressed+size > limits.ExportUncompressedMaxBytes {
				_ = f.Close()
				return errors.New("export file exceeded size limit during streaming")
			}
			if err := tw.WriteHeader(&tar.Header{
				Name:     e.relPath,
				Typeflag: tar.TypeReg,
				Size:     size,
				Mode:     int64(info.Mode().Perm()),
				ModTime:  info.ModTime().UTC(),
			}); err != nil {
				_ = f.Close()
				return err
			}
			fileHash := sha256.New()
			n, copyErr := buf.copyWithCancel(ctx, io.MultiWriter(tw, fileHash), io.LimitReader(f, size+1), -1)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			if n != size {
				return errors.New("file size changed during export")
			}
			actualUncompressed += n
			sumHex := hex.EncodeToString(fileHash.Sum(nil))
			manifestEntries = append(manifestEntries, daemonv1.ExportManifestEntry{
				Path:   e.relPath,
				Kind:   daemonv1.ExportEntryKindFile,
				Size:   n,
				Mode:   fmt.Sprintf("%04o", info.Mode().Perm()),
				SHA256: &sumHex,
			})
		}
	}

	if err := tw.Close(); err != nil {
		return err
	}
	if err := gw.Close(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	part2Hdr := make(textproto.MIMEHeader)
	part2Hdr.Set("Content-Disposition", `attachment; name="manifest"; filename="manifest.json"`)
	part2Hdr.Set("Content-Type", "application/json")
	part2, err := mw.CreatePart(part2Hdr)
	if err != nil {
		return err
	}

	manifest := daemonv1.ExportManifest{
		ManifestVersion:   daemonv1.ExportManifestVersion,
		Complete:          true,
		Source:            daemonv1.SourceSandbox,
		SandboxID:         sandboxID,
		PodUID:            podUID,
		ExportedAt:        daemonv1.FormatTimestamp(exportedAt),
		ArchiveSHA256:     hex.EncodeToString(chw.hash.Sum(nil)),
		ArchiveBytes:      chw.written,
		UncompressedBytes: actualUncompressed,
		EntryCount:        len(manifestEntries),
		Entries:           manifestEntries,
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if _, err := part2.Write(manifestBytes); err != nil {
		return err
	}
	return mw.Close()
}

// streamFile returns a structured error only before committing the response.
// Both passes are bounded by the initial stat, even if the file later grows.
func streamFile(ctx context.Context, w http.ResponseWriter, dst io.Writer, root *os.Root, path string, limit int64) *daemonOpError {
	f, info, err := openDownload(root, path)
	if err != nil {
		var op *daemonOpError
		if errors.As(err, &op) {
			return op
		}
		if os.IsNotExist(err) {
			return opErr(http.StatusNotFound, daemonv1.ErrCodePathNotFound, "file does not exist")
		}
		return opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "cannot open file")
	}
	defer f.Close()
	size := info.Size()
	if size > limit {
		return opErr(http.StatusRequestEntityTooLarge, daemonv1.ErrCodePayloadTooLarge, "file exceeds export limit")
	}
	var buf transferBuffer
	h := sha256.New()
	n, err := buf.copyWithCancel(ctx, h, f, size)
	if err == nil && n == size {
		_, err = f.Seek(0, io.SeekStart)
	}
	if ctx.Err() != nil {
		return opErr(http.StatusConflict, daemonv1.ErrCodeStopping, "file download canceled or deadline exceeded")
	}
	if err != nil || n != size {
		return opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "cannot prepare file download")
	}
	w.Header().Set("Content-Type", daemonv1.ContentTypeOctetStream)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set(daemonv1.HeaderContentSHA256, hex.EncodeToString(h.Sum(nil)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if n, err := buf.copyWithCancel(ctx, dst, f, size); err != nil || n != size {
		panic(http.ErrAbortHandler)
	}
	return nil
}

func openRegularFileNoSymlink(workRoot *os.Root, relPath string) (*os.File, os.FileInfo, error) {
	segs := strings.Split(relPath, "/")
	parentRoot, closeParent, err := openExportParent(workRoot, segs[:len(segs)-1])
	if err != nil {
		return nil, nil, err
	}
	if closeParent {
		defer parentRoot.Close()
	}
	leaf := segs[len(segs)-1]
	linfo, statErr := parentRoot.Lstat(leaf)
	if statErr != nil {
		return nil, nil, statErr
	}
	if !linfo.Mode().IsRegular() {
		return nil, nil, opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeUnsupportedFileType, "expected a regular file")
	}
	f, openErr := parentRoot.Open(leaf)
	if openErr != nil {
		return nil, nil, openErr
	}
	finfo, fstatErr := f.Stat()
	if fstatErr != nil || !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		_ = f.Close()
		return nil, nil, errors.New("opened file is not a regular file")
	}
	return f, finfo, nil
}
