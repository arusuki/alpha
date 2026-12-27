package platform

import (
	"os"
	"slices"
	"strings"
)

const WorkspaceName = "project-alpha-ops"

// Docker clients always select an explicit socket.
func DockerEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "DOCKER_HOST=") || strings.HasPrefix(entry, "DOCKER_CONTEXT=")
	})
}

func WorkspaceImage() string {
	if image := os.Getenv("PROJECT_ALPHA_WORKSPACE_IMAGE"); image != "" {
		return image
	}
	return "python:3.12-slim-bookworm"
}
