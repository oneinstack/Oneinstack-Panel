package utils

import (
	"archive/zip"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"io"
	"io/ioutil"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

type DirTreeRequest struct {
	Path         string // 起始目录
	ShowHidden   bool   // 是否显示隐藏文件
	DirOnly      bool   // 是否只显示目录
	ContainSub   bool   // 是否包含子目录
	MaxDepth     int    // 最大递归深度（建议不超过 3）
	MaxPerFolder int    // 每层最大文件/目录数量（建议 500~1000）
}

type FileNode struct {
	ID        string      `json:"id"`
	Name      string      `json:"name"`
	Path      string      `json:"path"`
	IsDir     bool        `json:"isDir"`
	Extension string      `json:"extension"`
	Children  []*FileNode `json:"children,omitempty"`
}

// DownloadFile 下载文件到指定路径
func DownloadFile(url string, destPath string) error {
	// 发起 HTTP GET 请求
	resp, err := http.Get(url)
	if err != nil {
		return fmt.Errorf("failed to download file: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bad status: %s", resp.Status)
	}
	// 创建文件
	out, err := os.Create(destPath)
	if err != nil {
		return fmt.Errorf("failed to create file: %v", err)
	}
	defer out.Close()

	// 将响应体复制到文件中
	_, err = io.Copy(out, resp.Body)
	if err != nil {
		return fmt.Errorf("failed to write data to file: %v", err)
	}

	fmt.Printf("Downloaded %s successfully.\n", destPath)
	return nil
}

// SetExecPermissions 设置指定目录及其子目录下所有文件的执行权限
func SetExecPermissions(dir string) error {
	return filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		// 只为文件设置执行权限，忽略目录
		if !info.IsDir() {
			err = os.Chmod(path, 0755)
			if err != nil {
				return fmt.Errorf("无法设置 %s 的执行权限: %v", path, err)
			}
			fmt.Printf("已设置执行权限: %s\n", path)
		}
		return nil
	})
}

func FormatBytes(bytes int64) string {
	if bytes < 0 {
		return fmt.Sprintf("-%s", FormatBytes(-bytes))
	}

	units := []string{"B", "KB", "MB", "GB", "TB"}
	var unitIndex int
	var value float64

	for unitIndex = 0; bytes >= 1024 && unitIndex < len(units)-1; unitIndex++ {
		value = float64(bytes) / 1024
		bytes = int64(value)
	}

	if unitIndex == 0 {
		return fmt.Sprintf("%dB", bytes)
	}

	// 格式化输出，保留两位小数
	return fmt.Sprintf("%.2f%s", value, units[unitIndex])
}

func LookupUser(uid int) string {
	user, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return fmt.Sprintf("无法查找用户: %v", err)
	}
	return user.Name
}

func LookupGroup(gid int) string {
	group, err := user.LookupGroupId(strconv.Itoa(gid))
	if err != nil {
		return fmt.Sprintf("无法查找组: %v", err)
	}
	return group.Name
}

func Zip(src string, zipPath string, noDir ...bool) error {
	err := os.MkdirAll(filepath.Dir(zipPath), 0755)
	if err != nil {
		return err
	}

	zFile, err := os.Create(zipPath)
	if err != nil {
		return err
	}
	defer zFile.Close()

	s, err := os.Stat(src)
	if err != nil {
		return err
	}

	w := zip.NewWriter(zFile)
	defer w.Close()

	srcAbs, err := filepath.Abs(src)
	if err != nil {
		return err
	}

	zipFile(srcAbs, "", s, w, !(len(noDir) > 0 && noDir[0]))
	return nil

}

func zipFile(src, path string, fileInfo os.FileInfo, w *zip.Writer, addme bool) error {
	if fileInfo.IsDir() {
		files, err := ioutil.ReadDir(src)
		if err != nil {
			return err
		}
		for _, f := range files {
			paths := path
			if addme {
				paths = filepath.Join(path, fileInfo.Name())
			}
			zipFile(filepath.Join(src, f.Name()), paths, f, w, true)
		}
	} else {
		file, err := os.Open(src)
		if err != nil {
			return err
		}
		defer file.Close()
		p := filepath.Join(path, fileInfo.Name())
		f, err := w.Create(p)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, file)
		if err != nil {
			return err
		}
	}
	return nil
}

func ScanDirectoryTree(req DirTreeRequest) ([]*FileNode, error) {
	if req.Path == "" {
		return nil, errors.New("路径不能为空")
	}
	if req.MaxDepth <= 0 {
		req.MaxDepth = 2
	}
	if req.MaxPerFolder <= 0 {
		req.MaxPerFolder = 1000
	}

	stat, err := os.Stat(req.Path)
	if err != nil || !stat.IsDir() {
		return nil, errors.New("路径无效或不是目录")
	}

	root := &FileNode{
		ID:        uuid.New().String(),
		Name:      filepath.Base(req.Path),
		Path:      req.Path,
		IsDir:     true,
		Extension: "",
	}

	children, err := scan(req.Path, req, 1)
	if err != nil {
		return nil, err
	}
	r := []*FileNode{root}
	root.Children = children
	return r, nil
}

func scan(path string, req DirTreeRequest, level int) ([]*FileNode, error) {
	if level > req.MaxDepth {
		return nil, nil
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}

	nodes := make([]*FileNode, 0, len(entries))
	var mu sync.Mutex
	var wg sync.WaitGroup
	count := 0

	for _, entry := range entries {
		if count >= req.MaxPerFolder {
			break
		}
		count++

		name := entry.Name()
		if !req.ShowHidden && strings.HasPrefix(name, ".") {
			continue
		}

		fullPath := filepath.Join(path, name)
		isDir := entry.IsDir()
		ext := ""
		if !isDir {
			ext = filepath.Ext(name)
		}
		if req.DirOnly && !isDir {
			continue
		}

		node := &FileNode{
			ID:        uuid.New().String(),
			Name:      name,
			Path:      fullPath,
			IsDir:     isDir,
			Extension: ext,
		}

		if isDir && req.ContainSub && level < req.MaxDepth {
			wg.Add(1)
			go func(n *FileNode, subPath string) {
				defer wg.Done()
				children, err := scan(subPath, req, level+1)
				if err == nil {
					n.Children = children
				}
			}(node, fullPath)
		}

		mu.Lock()
		nodes = append(nodes, node)
		mu.Unlock()
	}

	wg.Wait()

	sort.Slice(nodes, func(i, j int) bool {
		return strings.ToLower(nodes[i].Name) < strings.ToLower(nodes[j].Name)
	})

	return nodes, nil
}
