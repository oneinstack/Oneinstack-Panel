package filemanager

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

const UploadChunkBytes int64 = 8 << 20
const uploadDirectory = ".oneinstack-upload"

var uploadMu sync.Mutex

type UploadRequest struct {
	ID     string `json:"uploadId"`
	Path   string `json:"path"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Offset int64  `json:"offset"`
	UserID int64  `json:"-"`
}
type UploadResult struct {
	ID       string `json:"uploadId"`
	Offset   int64  `json:"offset"`
	Complete bool   `json:"complete"`
	Path     string `json:"path"`
}
type uploadMetadata struct {
	UserID int64  `json:"userId"`
	Target string `json:"target"`
	Size   int64  `json:"size"`
}

// UploadChunk uses a private directory on the target filesystem. os.Root keeps
// all accesses beneath the authorized root; the final hard link never replaces
// an existing file. The part size is the durable resume offset after a restart.
func (m *Manager) UploadChunk(request UploadRequest, source io.Reader, length, maxBytes int64, policy CapacityPolicy) (UploadResult, error) {
	uploadMu.Lock()
	defer uploadMu.Unlock()
	var result UploadResult
	if request.UserID <= 0 || request.Size < 0 || request.Size > maxBytes || request.Offset < 0 || length < 0 || length > UploadChunkBytes || request.Offset > request.Size || length > request.Size-request.Offset {
		return result, fmt.Errorf("%w: invalid uploadId/size/offset; chunk limit is 8 MB", ErrInvalidPath)
	}
	if request.ID != "" {
		if parsed, err := uuid.Parse(request.ID); err != nil || parsed.String() != request.ID {
			return result, ErrInvalidName
		}
	}
	target, err := m.Join(request.Path, request.Name)
	if err != nil {
		return result, err
	}
	parent, staging, err := m.openUploadDirectory(path.Dir(target), true)
	if err != nil {
		return result, err
	}
	defer parent.Close()
	defer staging.Close()
	if request.ID == "" {
		if request.Offset != 0 || length != 0 {
			return result, fmt.Errorf("%w: initialize upload before sending chunks", ErrInvalidPath)
		}
		listing, err := staging.Open(".")
		if err != nil {
			return result, err
		}
		entries, err := listing.ReadDir(-1)
		listing.Close()
		if err != nil {
			return result, err
		}
		// Only files created by this protocol are eligible for bounded expiry cleanup.
		active := 0
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			id := strings.TrimSuffix(entry.Name(), ".json")
			if _, err := uuid.Parse(id); err != nil {
				continue
			}
			if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
				_ = staging.Remove(id + ".part")
				_ = staging.Remove(id + ".json")
			} else {
				active++
			}
		}
		if active >= 32 {
			return result, fmt.Errorf("%w: too many unfinished uploads; resume or cancel them first", ErrInvalidPath)
		}
		request.ID = uuid.NewString()
		metadata, _ := json.Marshal(uploadMetadata{UserID: request.UserID, Target: target, Size: request.Size})
		file, err := staging.OpenFile(request.ID+".json", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return result, err
		}
		_, err = file.Write(metadata)
		if err == nil {
			err = file.Sync()
		}
		closeErr := file.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			_ = staging.Remove(request.ID + ".json")
			return result, err
		}
		part, err := staging.OpenFile(request.ID+".part", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			_ = staging.Remove(request.ID + ".json")
			return result, err
		}
		part.Close()
	}
	data, err := staging.ReadFile(request.ID + ".json")
	if err != nil {
		return result, err
	}
	var metadata uploadMetadata
	if json.Unmarshal(data, &metadata) != nil || metadata.UserID != request.UserID || metadata.Target != target || metadata.Size != request.Size {
		return result, ErrInvalidPath
	}
	result = UploadResult{ID: request.ID, Path: m.VirtualPath(target)}
	part, err := staging.OpenFile(request.ID+".part", os.O_RDWR, 0600)
	if err != nil {
		return result, err
	}
	defer part.Close()
	info, err := part.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return result, ErrNotRegular
	}
	result.Offset = info.Size()
	if result.Offset == request.Size {
		if err := publishUpload(staging, parent, part, request.ID+".part", path.Base(target)); err != nil {
			return result, err
		}
		result.Complete = true
		return result, nil
	}

	// A zero-length request is a read-only resume query. A stale chunk gets the
	// current offset so clients can safely retry after a lost response.
	if length == 0 || request.Offset != info.Size() {
		return result, nil
	}
	reservation, _, err := m.ReserveCapacity(length, policy)
	if err != nil {
		return result, err
	}
	defer reservation.Release()
	if _, err = part.Seek(request.Offset, io.SeekStart); err != nil {
		return result, err
	}
	written, err := io.Copy(part, io.LimitReader(source, length+1))
	if err != nil || written != length {
		_ = part.Truncate(request.Offset)
		if err != nil {
			return result, err
		}
		return result, fmt.Errorf("%w: chunk length mismatch", ErrInvalidPath)
	}
	if err := part.Sync(); err != nil {
		_ = part.Truncate(request.Offset)
		return result, err
	}
	result.Offset += written
	if result.Offset == request.Size {
		if err := publishUpload(staging, parent, part, request.ID+".part", path.Base(target)); err != nil {
			return result, err
		}
		// Retain the private hard link until client acknowledgement (or expiry),
		// so a lost final response can be resumed without uploading twice.
		result.Complete = true
	}

	return result, nil
}

// CancelUpload only removes a session belonging to this user and exact target.
func (m *Manager) CancelUpload(request UploadRequest) error {
	uploadMu.Lock()
	defer uploadMu.Unlock()
	if parsed, err := uuid.Parse(request.ID); err != nil || parsed.String() != request.ID {
		return ErrInvalidName
	}
	target, err := m.Join(request.Path, request.Name)
	if err != nil {
		return err
	}
	parent, staging, err := m.openUploadDirectory(path.Dir(target), false)
	if err != nil {
		return err
	}
	defer parent.Close()
	defer staging.Close()
	data, err := staging.ReadFile(request.ID + ".json")
	if err != nil {
		return err
	}
	var metadata uploadMetadata
	if json.Unmarshal(data, &metadata) != nil || request.UserID <= 0 || metadata.UserID != request.UserID || metadata.Target != target {
		return ErrInvalidPath
	}
	if err := staging.Remove(request.ID + ".part"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return staging.Remove(request.ID + ".json")
}

// Pin every parent component with O_NOFOLLOW. Directory renames or replacement
// symlinks must not redirect a scoped upload or substitute its staged payload.
type uploadStage struct{ *os.File }

func (m *Manager) openUploadDirectory(relative string, create bool) (*os.File, *uploadStage, error) {
	parent, err := m.root.Open(".")
	if err != nil {
		return nil, nil, err
	}
	fail := func(err error) (*os.File, *uploadStage, error) { parent.Close(); return nil, nil, err }
	for _, segment := range strings.Split(relative, "/") {
		if segment == "." {
			continue
		}
		fd, err := unix.Openat(int(parent.Fd()), segment, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return fail(err)
		}
		parent.Close()
		parent = os.NewFile(uintptr(fd), segment)
	}
	if create {
		if err := unix.Mkdirat(int(parent.Fd()), uploadDirectory, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			return fail(err)
		}
	}
	fd, err := unix.Openat(int(parent.Fd()), uploadDirectory, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fail(err)
	}
	staging := &uploadStage{os.NewFile(uintptr(fd), uploadDirectory)}
	info, err := staging.Stat()
	if err != nil {
		staging.Close()
		return fail(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode().Perm() != 0700 || !ok || int(stat.Uid) != os.Geteuid() {
		staging.Close()
		return fail(ErrReservedPath)
	}
	return parent, staging, nil
}
func (stage *uploadStage) Open(name string) (*os.File, error) {
	if name != "." {
		return nil, ErrInvalidPath
	}
	fd, err := unix.Dup(int(stage.Fd()))
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), uploadDirectory), nil
}
func (stage *uploadStage) OpenFile(name string, flag int, mode os.FileMode) (*os.File, error) {
	if !fs.ValidPath(name) || strings.Contains(name, "/") || name == "." {
		return nil, ErrInvalidPath
	}
	fd, err := unix.Openat(int(stage.Fd()), name, flag|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(mode.Perm()))
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}
func (stage *uploadStage) ReadFile(name string) ([]byte, error) {
	file, err := stage.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 4097))
	if len(data) > 4096 {
		return nil, ErrInvalidPath
	}
	return data, err
}
func (stage *uploadStage) Remove(name string) error {
	if !fs.ValidPath(name) || strings.Contains(name, "/") || name == "." {
		return ErrInvalidPath
	}
	return unix.Unlinkat(int(stage.Fd()), name, 0)
}
func publishUpload(stage *uploadStage, parent, part *os.File, partName, targetName string) error {
	fd, err := unix.Openat(int(parent.Fd()), targetName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err == nil {
		destination := os.NewFile(uintptr(fd), targetName)
		defer destination.Close()
		current, err := destination.Stat()
		if err != nil {
			return err
		}
		source, err := part.Stat()
		if err != nil {
			return err
		}
		if !os.SameFile(source, current) {
			return fs.ErrExist
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := part.Chmod(0644); err != nil {
		return err
	}
	return unix.Linkat(int(stage.Fd()), partName, int(parent.Fd()), targetName, 0)
}
