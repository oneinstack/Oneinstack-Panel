package container

import (
	"context"
	"strings"
)

// ValidateCreateImage checks the reference against the local Docker daemon.
// The queued task pulls missing images through the daemon's registry settings.
func (s *Service) ValidateCreateImage(ctx context.Context, reference string) error {
	const invalidReference = "镜像引用格式无效，请核对仓库名称、标签或摘要"
	if strings.ContainsAny(strings.TrimSpace(reference), " \t") {
		return &ContainerValidationErrors{Items: []ContainerValidationError{{Field: "image", Message: invalidReference}}}
	}
	if _, err := s.ImageAvailable(ctx, reference); err != nil {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "invalid reference") || strings.Contains(lower, "repository name must be lowercase") {
			return &ContainerValidationErrors{Items: []ContainerValidationError{{Field: "image", Message: invalidReference}}}
		}
		return err
	}
	return nil
}
