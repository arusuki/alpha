package platform

import "os"

const (
	WorkspaceEndpoint = "unix:///var/run/docker.sock"
	WorkspaceName     = "project-alpha-ops"
)

func WorkspaceImage() string {
	if image := os.Getenv("PROJECT_ALPHA_WORKSPACE_IMAGE"); image != "" {
		return image
	}
	return "python:3.12-slim-bookworm"
}
