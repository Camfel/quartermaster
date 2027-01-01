package config

import (
	"testing"

	"quartermaster/pkg/types"
)

func TestMergeStacks_UserRepoOverridesComponent(t *testing.T) {
	// Regression test: component stacks are merged first, user repos last.
	// A user-repo service with the same name must REPLACE the component
	// default — not be dropped (previously first-wins, so component defaults
	// silently won and repo overrides never landed).
	cm := NewConfigManager()

	component := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "component"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{
					Name:  "sabnzbd",
					Image: "lscr.io/linuxserver/sabnzbd:latest",
					Env: []types.EnvVar{
						{Name: "TZ", Value: "Etc/UTC"},
					},
				},
			},
		},
	}
	repo := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "repo"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{
					Name:  "sabnzbd",
					Image: "lscr.io/linuxserver/sabnzbd:latest",
					Env: []types.EnvVar{
						{Name: "TZ", Value: "Australia/Sydney"},
						{Name: "SAB_CONNECTIONS", Value: "30"},
					},
					Command: []string{"sh", "-c", "exec /init"},
				},
				{
					Name:  "repo-only",
					Image: "alpine:latest",
				},
			},
		},
	}

	merged := cm.MergeStacks(component, repo)

	if len(merged.Spec.Services) != 2 {
		t.Fatalf("expected 2 services, got %d", len(merged.Spec.Services))
	}

	var sab types.Service
	for _, s := range merged.Spec.Services {
		if s.Name == "sabnzbd" {
			sab = s
		}
	}
	if sab.Name != "sabnzbd" {
		t.Fatal("sabnzbd not found in merged stack")
	}

	// The repo override must win on conflicts.
	tz := ""
	conn := ""
	for _, e := range sab.Env {
		if e.Name == "TZ" {
			tz = e.Value
		}
		if e.Name == "SAB_CONNECTIONS" {
			conn = e.Value
		}
	}
	if tz != "Australia/Sydney" {
		t.Errorf("expected repo TZ to win, got %q", tz)
	}
	if conn != "30" {
		t.Errorf("expected SAB_CONNECTIONS=30, got %q", conn)
	}
	if len(sab.Command) == 0 {
		t.Error("expected repo command to win")
	}
}

func TestMergeStacks_AppendsNewServices(t *testing.T) {
	cm := NewConfigManager()

	base := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "base"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "base-svc", Image: "alpine:latest"},
			},
		},
	}
	additional := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "additional"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "new-svc", Image: "busybox:latest"},
			},
		},
	}

	merged := cm.MergeStacks(base, additional)
	if len(merged.Spec.Services) != 2 {
		t.Fatalf("expected 2 services, got %d", len(merged.Spec.Services))
	}
}

func TestLoadStack_Valid(t *testing.T) {
	cm := NewConfigManager()
	stack, err := cm.LoadStack("testdata/valid.yaml")

	if err != nil {
		t.Fatalf("Expected no error, got %v", err)
	}

	if stack.Metadata.Name != "test-stack" {
		t.Errorf("Expected name 'test-stack', got %s", stack.Metadata.Name)
	}

	if len(stack.Spec.Services) != 1 {
		t.Errorf("Expected 1 service, got %d", len(stack.Spec.Services))
	}

	if stack.Spec.Services[0].Env[0].Value != "hello" {
		t.Errorf("Expected env value 'hello', got %s", stack.Spec.Services[0].Env[0].Value)
	}
}

func TestLoadStack_Invalid(t *testing.T) {
	cm := NewConfigManager()
	_, err := cm.LoadStack("testdata/invalid.yaml")

	if err == nil {
		t.Fatal("Expected an error for invalid configuration, but got none")
	}
}

func TestLoadStack_FileNotFound(t *testing.T) {
	cm := NewConfigManager()
	_, err := cm.LoadStack("testdata/nonexistent.yaml")

	if err == nil {
		t.Fatal("Expected an error for non-existent file, but got none")
	}
}

func TestSaveAndLoadStack(t *testing.T) {
	cm := NewConfigManager()

	tmpDir := t.TempDir()
	lkgPath := tmpDir + "/lkg/stack.yaml"

	// Load a valid stack
	stack, err := cm.LoadStack("testdata/valid.yaml")
	if err != nil {
		t.Fatalf("LoadStack failed: %v", err)
	}

	// Save it to a new path (creates dirs)
	if err := cm.SaveStack(lkgPath, stack); err != nil {
		t.Fatalf("SaveStack failed: %v", err)
	}

	// Load it back
	reloaded, err := cm.LoadStack(lkgPath)
	if err != nil {
		t.Fatalf("LoadStack from saved path failed: %v", err)
	}

	if reloaded.Metadata.Name != stack.Metadata.Name {
		t.Errorf("Name mismatch: expected %q, got %q", stack.Metadata.Name, reloaded.Metadata.Name)
	}
	if len(reloaded.Spec.Services) != len(stack.Spec.Services) {
		t.Errorf("Service count mismatch: expected %d, got %d", len(stack.Spec.Services), len(reloaded.Spec.Services))
	}
}

func TestSaveStack_Invalid(t *testing.T) {
	cm := NewConfigManager()

	tmpDir := t.TempDir()
	path := tmpDir + "/bad.yaml"

	// Create an invalid stack (missing kind)
	badStack := &types.Stack{
		Version:  "1",
		Kind:     "WrongKind",
		Metadata: types.Metadata{Name: "test"},
	}

	err := cm.SaveStack(path, badStack)
	if err == nil {
		t.Fatal("Expected error saving invalid stack, got nil")
	}
}

// --- Enhanced Validation Tests ---

func TestValidate_DuplicateServiceName(t *testing.T) {
	cm := NewConfigManager()
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "web", Image: "nginx:latest"},
				{Name: "web", Image: "nginx:latest"},
			},
		},
	}
	err := cm.SaveStack(t.TempDir()+"/test.yaml", stack)
	if err == nil {
		t.Fatal("Expected error for duplicate service name")
	}
}

func TestValidate_InvalidImage(t *testing.T) {
	cm := NewConfigManager()
	cases := []string{
		"",                  // empty
		"image with spaces", // spaces
		"repo:tag:extra",    // multiple colons
		"alpine:",           // empty tag
		"alpine@sha256:abc", // malformed digest
	}
	for _, img := range cases {
		stack := &types.Stack{
			Version:  "1",
			Kind:     "Stack",
			Metadata: types.Metadata{Name: "test"},
			Spec: types.StackSpec{
				Services: []types.Service{
					{Name: "svc", Image: img},
				},
			},
		}
		err := cm.SaveStack(t.TempDir()+"/test.yaml", stack)
		if err == nil {
			t.Errorf("Expected error for invalid image %q", img)
		}
	}
}

func TestValidate_ValidImages(t *testing.T) {
	cm := NewConfigManager()
	cases := []string{
		"alpine",
		"alpine:latest",
		"library/alpine",
		"docker.io/library/alpine:latest",
		"nginx:1.25",
		"ghcr.io/owner/repo:v1.2.3",
		"localhost:5000/app:tag",
		"registry.example.com:5000/team/app",
		"ghcr.io/owner/repo@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"alpine@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"nginx:1.25@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	for _, img := range cases {
		stack := &types.Stack{
			Version:  "1",
			Kind:     "Stack",
			Metadata: types.Metadata{Name: "test"},
			Spec: types.StackSpec{
				Services: []types.Service{
					{Name: "svc", Image: img},
				},
			},
		}
		err := cm.SaveStack(t.TempDir()+"/test.yaml", stack)
		if err != nil {
			t.Errorf("Expected no error for valid image %q, got: %v", img, err)
		}
	}
}

func TestValidate_InvalidRestartPolicy(t *testing.T) {
	cm := NewConfigManager()
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "svc", Image: "alpine", RestartPolicy: "whenever"},
			},
		},
	}
	err := cm.SaveStack(t.TempDir()+"/test.yaml", stack)
	if err == nil {
		t.Fatal("Expected error for invalid restart policy")
	}
}

func TestValidate_IngressHostAndAlias(t *testing.T) {
	cm := NewConfigManager()
	newStack := func(host string, aliases []string) *types.Stack {
		return &types.Stack{
			Version:  "1",
			Kind:     "Stack",
			Metadata: types.Metadata{Name: "test"},
			Spec: types.StackSpec{Services: []types.Service{
				{Name: "svc", Image: "alpine", Ingress: &types.IngressConfig{Host: host, Port: 80, Aliases: aliases}},
			}},
		}
	}

	// Valid: bare host + bare alias (the ingress domain is appended later).
	if err := cm.SaveStack(t.TempDir()+"/ok.yaml", newStack("media", []string{"jellyfin"})); err != nil {
		t.Fatalf("valid ingress host/alias rejected: %v", err)
	}
	// Invalid host: comma/whitespace would corrupt the generated Caddyfile.
	if err := cm.SaveStack(t.TempDir()+"/badhost.yaml", newStack("media, other", nil)); err == nil {
		t.Fatal("expected error for invalid ingress host")
	}
	// Invalid alias.
	if err := cm.SaveStack(t.TempDir()+"/badalias.yaml", newStack("media", []string{"bad alias"})); err == nil {
		t.Fatal("expected error for invalid ingress alias")
	}
}

func TestValidate_ExecHealthcheckRejected(t *testing.T) {
	cm := NewConfigManager()
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{Services: []types.Service{
			{Name: "svc", Image: "alpine", HealthCheck: &types.HealthCheck{Type: "exec", Interval: "30s"}},
		}},
	}
	if err := cm.SaveStack(t.TempDir()+"/exec.yaml", stack); err == nil {
		t.Fatal("expected error for unsupported exec healthcheck")
	}
}

func TestValidate_PortCollision(t *testing.T) {
	cm := NewConfigManager()
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "svc-a", Image: "alpine", Ports: []types.Port{{Host: 8080, Container: 80}}},
				{Name: "svc-b", Image: "nginx", Ports: []types.Port{{Host: 8080, Container: 80}}},
			},
		},
	}
	err := cm.SaveStack(t.TempDir()+"/test.yaml", stack)
	if err == nil {
		t.Fatal("Expected error for port collision")
	}
}

func TestValidate_InvalidPort(t *testing.T) {
	cm := NewConfigManager()
	cases := []struct {
		host, container int
	}{
		{0, 80},     // host too low
		{65536, 80}, // host too high
		{80, 0},     // container too low
		{80, 65536}, // container too high
	}
	for _, c := range cases {
		stack := &types.Stack{
			Version:  "1",
			Kind:     "Stack",
			Metadata: types.Metadata{Name: "test"},
			Spec: types.StackSpec{
				Services: []types.Service{
					{Name: "svc", Image: "alpine", Ports: []types.Port{{Host: c.host, Container: c.container}}},
				},
			},
		}
		err := cm.SaveStack(t.TempDir()+"/test.yaml", stack)
		if err == nil {
			t.Errorf("Expected error for invalid port (host=%d, container=%d)", c.host, c.container)
		}
	}
}

func TestValidate_VolumeSourceTargetRequired(t *testing.T) {
	cm := NewConfigManager()

	// Missing source
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "svc", Image: "alpine", Volumes: []types.Volume{{Target: "/data"}}},
			},
		},
	}
	if err := cm.SaveStack(t.TempDir()+"/test.yaml", stack); err == nil {
		t.Fatal("Expected error for missing volume source")
	}

	// Missing target
	stack.Spec.Services[0].Volumes = []types.Volume{{Source: "/host/data"}}
	if err := cm.SaveStack(t.TempDir()+"/test2.yaml", stack); err == nil {
		t.Fatal("Expected error for missing volume target")
	}
}

func TestValidate_InvalidVolumeType(t *testing.T) {
	cm := NewConfigManager()
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "svc", Image: "alpine", Volumes: []types.Volume{{Source: "/s", Target: "/t", Type: "nfs"}}},
			},
		},
	}
	err := cm.SaveStack(t.TempDir()+"/test.yaml", stack)
	if err == nil {
		t.Fatal("Expected error for invalid volume type")
	}
}

func TestValidate_EnvNameRequired(t *testing.T) {
	cm := NewConfigManager()
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "svc", Image: "alpine", Env: []types.EnvVar{{Value: "bar"}}},
			},
		},
	}
	err := cm.SaveStack(t.TempDir()+"/test.yaml", stack)
	if err == nil {
		t.Fatal("Expected error for missing env name")
	}
}

func TestValidate_SecretRefRequired(t *testing.T) {
	cm := NewConfigManager()
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "svc", Image: "alpine", Secrets: []types.SecretRef{{Name: "mysecret"}}},
			},
		},
	}
	err := cm.SaveStack(t.TempDir()+"/test.yaml", stack)
	if err == nil {
		t.Fatal("Expected error for missing secret_ref")
	}
}

func TestValidate_HealthCheck(t *testing.T) {
	cm := NewConfigManager()

	// Invalid type
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "svc", Image: "alpine", HealthCheck: &types.HealthCheck{Type: "grpc", Interval: "10s"}},
			},
		},
	}
	if err := cm.SaveStack(t.TempDir()+"/test.yaml", stack); err == nil {
		t.Fatal("Expected error for invalid healthcheck type")
	}

	// Missing interval
	stack.Spec.Services[0].HealthCheck = &types.HealthCheck{Type: "http", Path: "/health"}
	if err := cm.SaveStack(t.TempDir()+"/test2.yaml", stack); err == nil {
		t.Fatal("Expected error for missing healthcheck interval")
	}

	// HTTP type missing path
	stack.Spec.Services[0].HealthCheck = &types.HealthCheck{Type: "http", Port: 8080, Interval: "10s"}
	if err := cm.SaveStack(t.TempDir()+"/test3.yaml", stack); err == nil {
		t.Fatal("Expected error for healthcheck http type missing path")
	}

	// TCP type missing port
	stack.Spec.Services[0].HealthCheck = &types.HealthCheck{Type: "tcp", Interval: "10s"}
	if err := cm.SaveStack(t.TempDir()+"/test4.yaml", stack); err == nil {
		t.Fatal("Expected error for healthcheck tcp type missing port")
	}

	// Valid healthcheck
	stack.Spec.Services[0].HealthCheck = &types.HealthCheck{Type: "http", Path: "/health", Port: 8080, Interval: "10s"}
	if err := cm.SaveStack(t.TempDir()+"/test5.yaml", stack); err != nil {
		t.Errorf("Expected no error for valid healthcheck, got: %v", err)
	}
}

func TestValidate_UserFormat(t *testing.T) {
	cm := NewConfigManager()
	cases := []string{
		"root",          // missing colon
		"1000:",         // missing gid
		":1000",         // missing uid
		"uid:gid:extra", // too many parts
	}
	for _, u := range cases {
		stack := &types.Stack{
			Version:  "1",
			Kind:     "Stack",
			Metadata: types.Metadata{Name: "test"},
			Spec: types.StackSpec{
				Services: []types.Service{
					{Name: "svc", Image: "alpine", User: u},
				},
			},
		}
		err := cm.SaveStack(t.TempDir()+"/test.yaml", stack)
		if err == nil {
			t.Errorf("Expected error for invalid user format %q", u)
		}
	}

	// Valid user format
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "svc", Image: "alpine", User: "1000:1000"},
			},
		},
	}
	if err := cm.SaveStack(t.TempDir()+"/test2.yaml", stack); err != nil {
		t.Errorf("Expected no error for valid user format, got: %v", err)
	}
}

func TestValidate_DependsOn(t *testing.T) {
	cm := NewConfigManager()

	// Self-dependency
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "svc", Image: "alpine", DependsOn: []string{"svc"}},
			},
		},
	}
	if err := cm.SaveStack(t.TempDir()+"/test.yaml", stack); err == nil {
		t.Fatal("Expected error for self-dependency")
	}

	// Unknown dependency — now allowed (services may be in other stacks).
	stack.Spec.Services[0].DependsOn = []string{"nonexistent"}
	if err := cm.SaveStack(t.TempDir()+"/test2.yaml", stack); err != nil {
		t.Fatal("Unexpected error for cross-stack dependency:", err)
	}

	// Valid dependency
	stack.Spec.Services = []types.Service{
		{Name: "db", Image: "postgres"},
		{Name: "web", Image: "nginx", DependsOn: []string{"db"}},
	}
	if err := cm.SaveStack(t.TempDir()+"/test3.yaml", stack); err != nil {
		t.Errorf("Expected no error for valid dependency, got: %v", err)
	}
}

func TestValidate_PortProtocol_DifferentProtoSamePort(t *testing.T) {
	// TCP and UDP on the same host port should be allowed (e.g. DNS, DHT)
	cm := NewConfigManager()
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "svc", Image: "alpine", Ports: []types.Port{
					{Host: 6881, Container: 6881, Protocol: "tcp"},
					{Host: 6881, Container: 6881, Protocol: "udp"},
				}},
			},
		},
	}
	err := cm.SaveStack(t.TempDir()+"/test.yaml", stack)
	if err != nil {
		t.Errorf("Expected no error for tcp+udp on same port, got: %v", err)
	}
}

func TestValidate_PortProtocol_SameProtoCollision(t *testing.T) {
	// Same protocol on the same host port should still collide
	cm := NewConfigManager()
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "svc-a", Image: "alpine", Ports: []types.Port{{Host: 8080, Container: 80, Protocol: "tcp"}}},
				{Name: "svc-b", Image: "nginx", Ports: []types.Port{{Host: 8080, Container: 80, Protocol: "tcp"}}},
			},
		},
	}
	err := cm.SaveStack(t.TempDir()+"/test.yaml", stack)
	if err == nil {
		t.Fatal("Expected error for same protocol port collision")
	}
}

func TestValidate_PortProtocol_DefaultIsTCP(t *testing.T) {
	// Omitting protocol defaults to "tcp", so two unspecified ports collide
	cm := NewConfigManager()
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "svc-a", Image: "alpine", Ports: []types.Port{{Host: 8080, Container: 80}}},
				{Name: "svc-b", Image: "nginx", Ports: []types.Port{{Host: 8080, Container: 80}}},
			},
		},
	}
	err := cm.SaveStack(t.TempDir()+"/test.yaml", stack)
	if err == nil {
		t.Fatal("Expected error for default-protocol port collision")
	}
}

func TestValidate_PortProtocol_InvalidProtocol(t *testing.T) {
	cm := NewConfigManager()
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "svc", Image: "alpine", Ports: []types.Port{{Host: 80, Container: 80, Protocol: "https"}}},
			},
		},
	}
	err := cm.SaveStack(t.TempDir()+"/test.yaml", stack)
	if err == nil {
		t.Fatal("Expected error for invalid protocol")
	}
}

func TestValidate_NetworkProfile(t *testing.T) {
	cm := NewConfigManager()

	// Invalid profile
	stack := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "test"},
		Spec: types.StackSpec{
			Services: []types.Service{
				{Name: "svc", Image: "alpine", Network: "bridge"},
			},
		},
	}
	if err := cm.SaveStack(t.TempDir()+"/test.yaml", stack); err == nil {
		t.Fatal("Expected error for invalid network profile")
	}

	// Valid profiles
	for _, profile := range []string{"public", "internal", "vpn", ""} {
		stack.Spec.Services[0].Network = profile
		err := cm.SaveStack(t.TempDir()+"/test-valid.yaml", stack)
		if err != nil {
			t.Errorf("Expected no error for profile %q, got: %v", profile, err)
		}
	}
}

func TestValidate_ServiceNameCharset(t *testing.T) {
	cm := NewConfigManager()
	newStack := func(name string) *types.Stack {
		return &types.Stack{
			Version:  "1",
			Kind:     "Stack",
			Metadata: types.Metadata{Name: "test"},
			Spec: types.StackSpec{Services: []types.Service{
				{Name: name, Image: "alpine"},
			}},
		}
	}

	for _, valid := range []string{"web", "node-exporter", "my_service", "qBittorrent"} {
		if err := cm.validate(newStack(valid)); err != nil {
			t.Errorf("expected %q to be a valid service name, got: %v", valid, err)
		}
	}
	for _, invalid := range []string{"bad name", "<script>", "name/evil", "name.evil", "-leading", "trailing-", ""} {
		if err := cm.validate(newStack(invalid)); err == nil {
			t.Errorf("expected %q to be rejected as a service name", invalid)
		}
	}
}

func TestValidate_BindMountSourceHardening(t *testing.T) {
	cm := NewConfigManager()
	newStack := func(source string, mountType string) *types.Stack {
		return &types.Stack{
			Version:  "1",
			Kind:     "Stack",
			Metadata: types.Metadata{Name: "test"},
			Spec: types.StackSpec{Services: []types.Service{
				{
					Name:  "svc",
					Image: "alpine",
					Volumes: []types.Volume{
						{Source: source, Target: "/data", Type: mountType},
					},
				},
			}},
		}
	}

	// Dangerous host paths must be rejected even with a ".." disguise.
	rejected := []string{
		"/",
		"/proc",
		"/proc/self",
		"/sys/class",
		"/dev",
		"/dev/mem",
		"/root",
		"/etc/quartermaster",
		"/etc/quartermaster/secrets",
		"/etc/shadow",
		"/var/../etc/shadow",
		"/run/containerd/containerd.sock",
		"/var/run/docker.sock",
		"relative/path",
	}
	for _, src := range rejected {
		if err := cm.validate(newStack(src, "bind")); err == nil {
			t.Errorf("expected bind source %q to be rejected", src)
		}
	}

	// Ordinary data paths and GPU device nodes remain valid.
	for _, src := range []string{"/srv/media", "/mnt/data/downloads", "/dev/dri", "/dev/nvidia0"} {
		if err := cm.validate(newStack(src, "bind")); err != nil {
			t.Errorf("expected bind source %q to be accepted, got: %v", src, err)
		}
	}

	// Read-only host rootfs/proc/sys are allowed for host metrics exporters,
	// while writable mounts remain rejected.
	for _, src := range []string{"/", "/proc", "/sys"} {
		stack := newStack(src, "bind")
		stack.Spec.Services[0].Volumes[0].ReadOnly = true
		if err := cm.validate(stack); err != nil {
			t.Errorf("expected read-only bind source %q to be accepted, got: %v", src, err)
		}
	}
}

func TestMergeStacks_LaterWins(t *testing.T) {
	cm := NewConfigManager()
	base := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "base"},
		Spec: types.StackSpec{Services: []types.Service{
			{Name: "shared", Image: "component:v1"},
			{Name: "base-only", Image: "base:v1"},
		}},
	}
	additional := &types.Stack{
		Version:  "1",
		Kind:     "Stack",
		Metadata: types.Metadata{Name: "user"},
		Spec: types.StackSpec{Services: []types.Service{
			{Name: "shared", Image: "user:v2", Network: "internal"},
			{Name: "user-only", Image: "user:v1"},
		}},
	}

	merged := cm.MergeStacks(base, additional)

	if merged.Metadata.Name != "base" {
		t.Errorf("expected base metadata to be preserved, got %q", merged.Metadata.Name)
	}
	if len(merged.Spec.Services) != 3 {
		t.Fatalf("expected 3 services, got %d", len(merged.Spec.Services))
	}
	byName := make(map[string]string, len(merged.Spec.Services))
	for _, svc := range merged.Spec.Services {
		byName[svc.Name] = svc.Image
	}
	if byName["shared"] != "user:v2" {
		t.Errorf("expected the later stack to override 'shared', got %q", byName["shared"])
	}
	// The whole service is replaced, not just the image.
	var shared *types.Service
	for i := range merged.Spec.Services {
		if merged.Spec.Services[i].Name == "shared" {
			shared = &merged.Spec.Services[i]
		}
	}
	if shared == nil || shared.Network != "internal" {
		t.Errorf("expected the later stack's full definition, got %+v", shared)
	}
	if byName["base-only"] != "base:v1" {
		t.Errorf("base-only service should be preserved, got %q", byName["base-only"])
	}
	if byName["user-only"] != "user:v1" {
		t.Errorf("user-only service should be appended, got %q", byName["user-only"])
	}
}
