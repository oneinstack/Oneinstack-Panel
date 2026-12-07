package container

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

var ErrImagePreflightUnavailable = errors.New("image preflight unavailable")

// ValidateCreateImage verifies a local image or registry manifest without
// downloading layers. Old clients can use an explicitly pre-pulled local image.
func (s *Service) ValidateCreateImage(ctx context.Context, reference string) error {
	available, err := s.ImageAvailable(ctx, reference)
	if err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "invalid reference") || strings.Contains(lower, "repository name must be lowercase") {
			return &ContainerValidationErrors{Items: []ContainerValidationError{{Field: "image", Message: "镜像引用格式无效，请核对仓库名称、标签或摘要"}}}
		}
		return err
	}
	if available {
		return nil
	}
	_, err = s.run(ctx, "manifest", "inspect", reference)
	if err == nil {
		return nil
	}
	lower := strings.ToLower(err.Error())
	invalid := ""
	switch {
	case strings.Contains(lower, "no such manifest"), strings.Contains(lower, "manifest unknown"), strings.Contains(lower, "not found"), strings.Contains(lower, "denied"), strings.Contains(lower, "unauthorized"), strings.Contains(lower, "authentication required"):
		invalid = "镜像或标签不存在，或仓库未授权；请核对引用，或先在镜像页完成拉取后选择本地镜像"
	case strings.Contains(lower, "not a docker command"), strings.Contains(lower, "unknown command"), strings.Contains(lower, "experimental"):
		invalid = "当前 Docker CLI 不支持镜像清单预检；请先在镜像页拉取镜像，再选择本地镜像创建容器"
	}
	if invalid != "" {
		return &ContainerValidationErrors{Items: []ContainerValidationError{{Field: "image", Message: invalid}}}
	}
	return fmt.Errorf("%w: 无法确认远端镜像可用性，请检查网络、仓库认证或先拉取为本地镜像", ErrImagePreflightUnavailable)
}
