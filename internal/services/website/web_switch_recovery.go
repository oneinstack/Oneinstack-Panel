package website

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"oneinstack/app"
	"oneinstack/internal/models"
	"oneinstack/internal/services/legacyoneinstack"

	"github.com/google/uuid"
)

type webSwitchCheck struct {
	Probe    switchProbe
	Response switchResponse
}

type webSwitchCheckpoint struct {
	Source, Target        switchRuntime
	Listeners             []string
	Probes                []webSwitchCheck
	Backup                string
	Root                  string
	Sites                 []int64
	PreviousTargets       map[string]string
	MainBefore, MainAfter string
}

type webSwitchFileJournal struct {
	Files        map[string]string
	SourceHashes map[string]string
	Targets      map[string]string
}

func webSwitchCheckpointPath(taskID string) (string, error) {
	id, err := uuid.Parse(taskID)
	if err != nil || id.String() != taskID {
		return "", errors.New("invalid Web switch task identity")
	}
	return filepath.Join(app.GetBasePath(), "web-switch", taskID+".json"), nil
}

func checkPendingWebSwitch() error {
	entries, err := os.ReadDir(filepath.Join(app.GetBasePath(), "web-switch"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			return runtimeActionError("RECOVERY_REQUIRED: 有尚未完成恢复的 Web 切换任务")
		}
	}
	return nil
}

func (checkpoint *webSwitchCheckpoint) save(taskID, backup, root string, sites []models.Website) error {
	path, err := webSwitchCheckpointPath(taskID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	checkpoint.Root, checkpoint.Backup = root, backup
	checkpoint.PreviousTargets = make(map[string]string)
	for _, site := range sites {
		checkpoint.Sites = append(checkpoint.Sites, site.ID)
		name := site.Name + ".conf"
		content, err := legacyoneinstack.ReadFile(filepath.Join(root, checkpoint.Target.Engine, name))
		if err == nil {
			checkpoint.PreviousTargets[name] = fmt.Sprintf("%x", sha256.Sum256(content))
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	main, err := legacyoneinstack.ReadFile(checkpoint.Target.Main)
	if err != nil {
		return err
	}
	checkpoint.MainBefore = fmt.Sprintf("%x", sha256.Sum256(main))
	checkpoint.MainAfter = checkpoint.MainBefore
	if len(sites) > 0 {
		include := filepath.ToSlash(filepath.Join(root, checkpoint.Target.Engine)) + "/*.conf"
		updated, err := layoutManagedNginxInclude(string(main), include, true)
		if err != nil {
			return err
		}
		checkpoint.MainAfter = fmt.Sprintf("%x", sha256.Sum256([]byte(updated)))
	}
	if err := writeWebSwitchFile(filepath.Join(backup, "target-main.before"), main); err != nil {
		return err
	}
	data, err := json.Marshal(checkpoint)
	if err != nil {
		return err
	}
	return writeWebSwitchFile(path, data)
}

func writeWebSwitchFile(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".web-switch-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	// Link publishes all bytes at once while refusing to replace another
	// task's recovery record.
	return os.Link(file.Name(), path)
}

func clearWebSwitchCheckpoint(taskID string) error {
	path, err := webSwitchCheckpointPath(taskID)
	if err != nil {
		return err
	}
	err = os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func RecoverWebServerSwitch(ctx context.Context, taskID string) (string, string) {
	path, err := webSwitchCheckpointPath(taskID)
	if err != nil {
		return "recovery_required", "切换任务恢复标识无效"
	}
	_, err = os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := app.DB().Where("task_id = ?", taskID).Delete(&models.WebsiteOperationLock{}).Error; err != nil {
			return "recovery_required", "无法释放中断切换任务持有的网站锁"
		}
		return "", ""
	}
	if err == nil {
		err = recoverWebSwitch(ctx, taskID, path)
	}
	if err == nil {
		err = app.DB().Where("task_id = ?", taskID).Delete(&models.WebsiteOperationLock{}).Error
	}
	if err != nil {
		return "recovery_required", "无法自动核验 Web 切换状态，已保留原配置及任务恢复记录"
	}
	return "recovered", "Web 服务和监听已按切换事务的提交状态恢复"
}

func recoverWebSwitch(ctx context.Context, taskID, path string) error {
	webServerConfigMu.Lock()
	defer webServerConfigMu.Unlock()
	data, err := legacyoneinstack.ReadFile(path)
	if err != nil {
		return err
	}
	var checkpoint webSwitchCheckpoint
	if err := json.Unmarshal(data, &checkpoint); err != nil {
		return err
	}
	root := filepath.Dir(managedVhostDir(checkpoint.Source.Engine))
	if checkpoint.Root != root || filepath.Dir(checkpoint.Backup) != root || !strings.HasPrefix(filepath.Base(checkpoint.Backup), ".web-runtime-switch-") ||
		!CanSwitchWebEngines(checkpoint.Source.Engine, checkpoint.Target.Engine) {
		return errors.New("invalid Web switch recovery paths")
	}
	database := app.DB()
	source, err := readSwitchRuntime(ctx, database, checkpoint.Source.Engine)
	if err != nil || source.Identity != checkpoint.Source.Identity || source.Main != checkpoint.Source.Main {
		return errors.New("source unit was changed after the Web switch")
	}
	target, err := readSwitchRuntime(ctx, database, checkpoint.Target.Engine)
	if err != nil || target.Identity != checkpoint.Target.Identity || target.Main != checkpoint.Target.Main {
		return errors.New("target unit was changed after the Web switch")
	}
	committed, err := checkpoint.isCommitted(ctx)
	if err != nil {
		return err
	}
	if committed {
		if source.PID != 0 {
			if err := stopSwitchRuntime(ctx, database, source); err != nil {
				return err
			}
		}
		if target.PID == 0 {
			if err := switchSystemctl(ctx, "start", target); err != nil {
				return err
			}
		}
		if err := checkpoint.verify(ctx, target); err != nil {
			return err
		}
		return clearWebSwitchCheckpoint(taskID)
	}
	if target.PID != 0 {
		if err := stopSwitchRuntime(ctx, database, target); err != nil {
			return err
		}
	}
	if err := checkpoint.restoreFiles(); err != nil {
		return err
	}
	if target.Enabled {
		if err := switchSystemctl(ctx, "disable", target); err != nil {
			return err
		}
	}
	if checkpoint.Source.Enabled && !source.Enabled {
		if err := switchSystemctl(ctx, "enable", source); err != nil {
			return err
		}
	}
	if source.PID == 0 {
		if err := switchSystemctl(ctx, "start", source); err != nil {
			return err
		}
	}
	if err := checkpoint.verify(ctx, source); err != nil {
		return err
	}
	return clearWebSwitchCheckpoint(taskID)
}

func (checkpoint *webSwitchCheckpoint) isCommitted(ctx context.Context) (bool, error) {
	if len(checkpoint.Sites) == 0 {
		data, err := legacyoneinstack.ReadFile(filepath.Join(checkpoint.Backup, "committed"))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return strings.TrimSpace(string(data)) == checkpoint.Target.Engine, err
	}
	var rows []models.Website
	if err := app.DB().WithContext(ctx).Where("id IN ?", checkpoint.Sites).Find(&rows).Error; err != nil {
		return false, err
	}
	if len(rows) != len(checkpoint.Sites) {
		return false, errors.New("Web switch site inventory changed")
	}
	owner := rows[0].Engine
	for _, row := range rows {
		if row.Engine != owner {
			return false, errors.New("Web switch ownership is inconsistent")
		}
	}
	if owner != checkpoint.Source.Engine && owner != checkpoint.Target.Engine {
		return false, errors.New("Web switch site ownership changed")
	}
	return owner == checkpoint.Target.Engine, nil
}

func (checkpoint *webSwitchCheckpoint) verify(ctx context.Context, runtime switchRuntime) error {
	probes := make([]switchProbe, 0, len(checkpoint.Probes))
	baseline := make(map[switchProbe]switchResponse, len(checkpoint.Probes))
	for _, check := range checkpoint.Probes {
		probes = append(probes, check.Probe)
		baseline[check.Probe] = check.Response
	}
	return verifyWebSwitchRuntime(ctx, app.DB(), runtime, checkpoint.Listeners, probes, baseline)
}

func (checkpoint *webSwitchCheckpoint) restoreFiles() error {
	if len(checkpoint.Sites) == 0 {
		return nil
	}
	data, err := legacyoneinstack.ReadFile(filepath.Join(checkpoint.Backup, "sources.json"))
	if err != nil {
		return err
	}
	var journal webSwitchFileJournal
	if err := json.Unmarshal(data, &journal); err != nil {
		return err
	}
	for path, saved := range journal.Files {
		if filepath.Dir(path) != filepath.Join(checkpoint.Root, checkpoint.Source.Engine) || !configNamePattern.MatchString(filepath.Base(path)) ||
			filepath.Dir(saved) != checkpoint.Backup || !strings.HasSuffix(saved, ".conf.bak") {
			return errors.New("invalid original Web vhost recovery path")
		}
		if content, err := legacyoneinstack.ReadFile(path); err == nil {
			if fmt.Sprintf("%x", sha256.Sum256(content)) != journal.SourceHashes[path] {
				return errors.New("original Web vhost was externally changed")
			}
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		data, err := legacyoneinstack.ReadFile(saved)
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != journal.SourceHashes[path] {
			return errors.New("original Web vhost backup could not be authenticated")
		}
		if err := os.Rename(saved, path); err != nil {
			return err
		}
	}
	for name, hash := range journal.Targets {
		if !configNamePattern.MatchString(name) {
			return errors.New("invalid target Web vhost recovery path")
		}
		if _, exists := checkpoint.PreviousTargets[name]; exists {
			continue
		}
		path := filepath.Join(checkpoint.Root, checkpoint.Target.Engine, name)
		content, err := legacyoneinstack.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(content)) != hash {
			return errors.New("target Web vhost was externally changed")
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	content, err := legacyoneinstack.ReadFile(checkpoint.Target.Main)
	if err != nil {
		return err
	}
	if hash := fmt.Sprintf("%x", sha256.Sum256(content)); hash != checkpoint.MainBefore {
		if hash != checkpoint.MainAfter {
			return errors.New("target main configuration was externally changed")
		}
		original, err := legacyoneinstack.ReadFile(filepath.Join(checkpoint.Backup, "target-main.before"))
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(original)) != checkpoint.MainBefore {
			return errors.New("target main configuration backup could not be authenticated")
		}
		if err := atomicWritePreservedMainConfig(filepath.Dir(checkpoint.Target.Main), checkpoint.Target.Main, original); err != nil {
			return err
		}
	}
	rotation, err := legacyoneinstack.ReadFile(filepath.Join(checkpoint.Backup, "logrotate.conf.bak"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	current, err := legacyoneinstack.ReadFile(logRotationPath)
	if err != nil {
		return err
	}
	if string(current) != string(rotation) {
		if !strings.HasPrefix(string(current), logRotationMarker) || !strings.Contains(string(current), checkpoint.Target.Unit) {
			return errors.New("log rotation rules were externally changed")
		}
		return atomicWriteConfig(filepath.Dir(logRotationPath), logRotationPath, rotation)
	}
	return nil
}
