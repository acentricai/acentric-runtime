// Package sandbox provides core.SandboxProvider implementations.
package sandbox

import (
	"context"
	"errors"

	"github.com/acentricai/acentric-runtime/internal/core"
	"github.com/acentricai/acentric-runtime/internal/protocol"
)

// DockerProvider advertises the local Docker sandbox backend catalog entry.
type DockerProvider struct{}

var _ core.SandboxProvider = (*DockerProvider)(nil)

func NewDockerProvider() *DockerProvider { return &DockerProvider{} }

func (d *DockerProvider) Spec() protocol.SandboxProvider {
	return protocol.SandboxProvider{
		ID:          "docker",
		Name:        "Docker",
		Auth:        "none",
		Idle:        "engine",
		Persistence: "persistent",
		Templates:   "image",
		Sizing: protocol.SandboxSizing{
			Mode:     "custom",
			VCPU:     &protocol.SandboxSizeRange{Min: 1, Max: 16},
			MemoryGB: &protocol.SandboxSizeRange{Min: 1, Max: 64},
		},
	}
}

func (d *DockerProvider) WhoAmI(_ context.Context, _ protocol.Secret, _ map[string]string) (string, error) {
	return "local-docker", nil
}

func (d *DockerProvider) Create(_ context.Context, _ core.SandboxCreateParams) (string, error) {
	return "", errors.New("docker daemon provisioning requires docker CLI in runtime environment")
}

func (d *DockerProvider) State(_ context.Context, _ protocol.Secret, _ map[string]string, _ string) (protocol.SandboxState, error) {
	return protocol.SandboxUnknown, nil
}

func (d *DockerProvider) Start(_ context.Context, _ protocol.Secret, _ map[string]string, _ string, _ int) error {
	return errors.New("docker daemon unavailable")
}

func (d *DockerProvider) Stop(_ context.Context, _ protocol.Secret, _ map[string]string, _ string) error {
	return nil
}

func (d *DockerProvider) KeepFor(_ context.Context, _ protocol.Secret, _ map[string]string, _ string, _ int) error {
	return nil
}

func (d *DockerProvider) Delete(_ context.Context, _ protocol.Secret, _ map[string]string, _ string) error {
	return nil
}

func (d *DockerProvider) BuildTemplate(_ context.Context, _ protocol.Secret, _ map[string]string, _ string, src protocol.SandboxTemplateSource) (string, string, error) {
	return src.Image, "registered image " + src.Image, nil
}

func (d *DockerProvider) DeleteTemplate(_ context.Context, _ protocol.Secret, _ map[string]string, _ string) error {
	return nil
}
