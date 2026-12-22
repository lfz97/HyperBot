package sysservice

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kardianos/service"
)

type fakeService struct {
	mu           sync.Mutex
	platform     string
	name         string
	status       service.Status
	statusErr    error
	installErr   error
	uninstallErr error
	startErr     error
	stopErr      error
	restartErr   error
	ops          []string
	runFunc      func() error
	onStop       func()
}

func (f *fakeService) Run() error {
	if f.runFunc != nil {
		return f.runFunc()
	}
	return nil
}

func (f *fakeService) Start() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "start")
	if f.startErr != nil {
		return f.startErr
	}
	f.status = service.StatusRunning
	f.statusErr = nil
	return nil
}

func (f *fakeService) Stop() error {
	f.mu.Lock()
	f.ops = append(f.ops, "stop")
	err := f.stopErr
	if err == nil && f.status == service.StatusRunning {
		f.status = service.StatusStopped
	}
	cb := f.onStop
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
	return err
}

func (f *fakeService) Restart() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "restart")
	if f.restartErr != nil {
		return f.restartErr
	}
	f.status = service.StatusRunning
	f.statusErr = nil
	return nil
}

func (f *fakeService) Install() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "install")
	if f.installErr != nil {
		return f.installErr
	}
	f.status = service.StatusStopped
	f.statusErr = nil
	return nil
}

func (f *fakeService) Uninstall() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, "uninstall")
	if f.uninstallErr != nil {
		return f.uninstallErr
	}
	f.status = service.StatusUnknown
	f.statusErr = service.ErrNotInstalled
	return nil
}

func (f *fakeService) Logger(chan<- error) (service.Logger, error)       { return nil, nil }
func (f *fakeService) SystemLogger(chan<- error) (service.Logger, error) { return nil, nil }
func (f *fakeService) String() string                                    { return f.name }
func (f *fakeService) Platform() string                                  { return f.platform }
func (f *fakeService) Status() (service.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, f.statusErr
}

func (f *fakeService) recordedOps() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]string, len(f.ops))
	copy(cp, f.ops)
	return cp
}

func TestBuildServeArgsAndTempBinaryDetection(t *testing.T) {
	args := BuildServeArgs(Config{
		HomeDir:  "/home/alice/.hyperbot",
		WorkDir:  "/home/alice/project",
		LogLevel: "debug",
		Addr:     "127.0.0.1:19876",
		Token:    "secret-tok",
	})
	want := []string{
		"serve",
		"--home", "/home/alice/.hyperbot",
		"--workdir", "/home/alice/project",
		"--log-level", "debug",
		"--addr", "127.0.0.1:19876",
		"--token", "secret-tok",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("BuildServeArgs = %v, want %v", args, want)
	}

	if !IsLikelyTempGoRunBinary("/tmp/go-build123456/b001/exe/HyperBot") {
		t.Error("expected go-build exe path to be flagged as temporary")
	}
	if IsLikelyTempGoRunBinary("/usr/local/bin/HyperBot") {
		t.Error("did not expect permanent binary path to be flagged as temporary")
	}
}

func TestBuildKardianosConfigAcrossPlatforms(t *testing.T) {
	t.Run("linux systemd user", func(t *testing.T) {
		sc := buildKardianosConfig("linux", "linux-systemd", Config{
			Scope:      ScopeUser,
			Executable: "/home/lfz/bin/hyperbot",
			HomeDir:    "/home/lfz/.hyperbot",
			WorkDir:    "/home/lfz",
			LogsDir:    "/home/lfz/.hyperbot/logs",
			UserHome:   "/home/lfz",
			UserName:   "lfz",
			EnvPath:    `/usr/local/bin:/mnt/c/Program Files/Git/cmd:/tmp/100%safe`,
		}, true)

		if sc.Name != DefaultLinuxServiceName {
			t.Fatalf("Name = %q, want %q", sc.Name, DefaultLinuxServiceName)
		}
		if sc.UserName != "" {
			t.Fatalf("UserName must be empty for systemd user unit, got %q", sc.UserName)
		}
		if sc.WorkingDirectory != "/home/lfz" {
			t.Fatalf("WorkingDirectory = %q, want /home/lfz", sc.WorkingDirectory)
		}
		if got, _ := sc.Option["UserService"].(bool); !got {
			t.Fatalf("expected Option[UserService]=true")
		}
		if got, _ := sc.Option["Restart"].(string); got != "on-failure" {
			t.Fatalf("Option[Restart] = %q, want on-failure", got)
		}
		script, _ := sc.Option["SystemdScript"].(string)
		if !strings.Contains(script, "WantedBy=default.target") {
			t.Fatalf("expected user systemd template to target default.target:\n%s", script)
		}
		if !strings.Contains(script, "WorkingDirectory={{WorkingDirectory | cmdEscape}}") {
			t.Fatalf("expected WorkingDirectory to use unquoted cmdEscape:\n%s", script)
		}
		if sc.EnvVars["HOME"] != "/home/lfz" {
			t.Fatalf("HOME = %q", sc.EnvVars["HOME"])
		}
		wantPath := `"/usr/local/bin:/mnt/c/Program Files/Git/cmd:/tmp/100%%safe"`
		if sc.EnvVars["PATH"] != wantPath {
			t.Fatalf("PATH = %q, want %q", sc.EnvVars["PATH"], wantPath)
		}
		if len(sc.Dependencies) != 0 {
			t.Fatalf("user systemd unit should not set system-only Dependencies, got %v", sc.Dependencies)
		}
	})

	t.Run("linux systemd system", func(t *testing.T) {
		sc := buildKardianosConfig("linux", "linux-systemd", Config{
			Scope:      ScopeSystem,
			Executable: "/usr/local/bin/hyperbot",
			HomeDir:    "/home/lfz/.hyperbot",
			WorkDir:    "/home/lfz",
			UserHome:   "/home/lfz",
			UserName:   "lfz",
		}, true)
		if sc.UserName != "lfz" {
			t.Fatalf("UserName = %q, want lfz", sc.UserName)
		}
		if _, has := sc.Option["UserService"]; has {
			t.Fatalf("system scope must not set UserService option")
		}
		script, _ := sc.Option["SystemdScript"].(string)
		if !strings.Contains(script, "WantedBy=multi-user.target") {
			t.Fatalf("expected system systemd template to target multi-user.target:\n%s", script)
		}
		if len(sc.Dependencies) == 0 || sc.Dependencies[0] != "After=network-online.target" {
			t.Fatalf("unexpected system Dependencies: %v", sc.Dependencies)
		}
	})

	t.Run("darwin launchd user", func(t *testing.T) {
		sc := buildKardianosConfig("darwin", "darwin-launchd", Config{
			Scope:      ScopeUser,
			Executable: "/opt/homebrew/bin/HyperBot",
			HomeDir:    "/Users/alice/.hyperbot",
			WorkDir:    "/Users/alice",
			LogsDir:    "/Users/alice/.hyperbot/logs",
			UserHome:   "/Users/alice",
			UserName:   "alice",
			EnvPath:    "/usr/bin:/bin",
		}, true)
		if sc.Name != DefaultDarwinLabel {
			t.Fatalf("Name = %q, want %q", sc.Name, DefaultDarwinLabel)
		}
		if sc.UserName != "" {
			t.Fatalf("LaunchAgent must not set UserName, got %q", sc.UserName)
		}
		if got, _ := sc.Option["UserService"].(bool); !got {
			t.Fatal("expected UserService=true")
		}
		if got, _ := sc.Option["RunAtLoad"].(bool); !got {
			t.Fatal("expected RunAtLoad=true")
		}
		if got, _ := sc.Option["KeepAlive"].(bool); !got {
			t.Fatal("expected KeepAlive=true")
		}
		if got, _ := sc.Option["LogDirectory"].(string); got != "/Users/alice/.hyperbot/logs" {
			t.Fatalf("LogDirectory = %q", got)
		}
		if !strings.Contains(sc.EnvVars["PATH"], "/opt/homebrew/bin") {
			t.Fatalf("expected macOS PATH to include Homebrew bin, got %q", sc.EnvVars["PATH"])
		}
	})

	t.Run("windows scm", func(t *testing.T) {
		sc := buildKardianosConfig("windows", "windows-service", Config{
			Scope:      ScopeUser, // forced to system on windows
			Executable: `C:\HyperBot\HyperBot.exe`,
			HomeDir:    `C:\Users\alice\.hyperbot`,
			WorkDir:    `C:\Users\alice`,
			UserName:   "alice",
		}, true)
		if sc.Name != DefaultWindowsServiceName {
			t.Fatalf("Name = %q, want %q", sc.Name, DefaultWindowsServiceName)
		}
		if sc.UserName != "" {
			t.Fatalf("Windows SCM config must not set UserName without password, got %q", sc.UserName)
		}
		if sc.WorkingDirectory != "" {
			t.Fatalf("Windows SCM does not support WorkingDirectory, got %q", sc.WorkingDirectory)
		}
		if len(sc.EnvVars) != 0 {
			t.Fatalf("Windows SCM config should inherit host environment, got EnvVars=%v", sc.EnvVars)
		}
		if sc.Option["StartType"] != "automatic" || sc.Option["OnFailure"] != "restart" {
			t.Fatalf("unexpected Windows options: %+v", sc.Option)
		}
	})
}

func TestManagerInstallIdempotentAndNotes(t *testing.T) {
	tmp := t.TempDir()
	fake := &fakeService{
		platform:  "linux-systemd",
		name:      DefaultLinuxServiceName,
		status:    service.StatusUnknown,
		statusErr: service.ErrNotInstalled,
	}

	var capturedCfg *service.Config
	var removedPaths []string
	mgr := &serviceManager{
		goos:     "linux",
		platform: func() string { return "linux-systemd" },
		newService: func(_ service.Interface, c *service.Config) (service.Service, error) {
			capturedCfg = c
			return fake, nil
		},
		isRoot:      func() bool { return false },
		resolveUser: func(Scope) (string, string) { return "alice", tmp },
		lookPath:    func(file string) (string, error) { return "/usr/bin/" + file, nil },
		runCmd: func(_ context.Context, name string, args ...string) (string, error) {
			if name == "loginctl" {
				return "no", nil
			}
			return "", nil
		},
		removeFile: func(path string) error {
			removedPaths = append(removedPaths, path)
			return os.ErrNotExist
		},
		mkdirAll: os.MkdirAll,
	}

	homeDir := filepath.Join(tmp, ".hyperbot")
	res, err := mgr.install(context.Background(), Config{
		Scope:      ScopeUser,
		Executable: filepath.Join(tmp, "go-build123", "b001", "exe", "HyperBot"),
		HomeDir:    homeDir,
		WorkDir:    tmp,
	})
	if err != nil {
		t.Fatalf("fresh install failed: %v", err)
	}
	if !res.Installed || !res.Running || !res.Enabled || res.State != "running" {
		t.Fatalf("unexpected install status: %+v", res.Status)
	}
	if res.ServiceName != DefaultLinuxUnitName {
		t.Fatalf("ServiceName = %q, want %q", res.ServiceName, DefaultLinuxUnitName)
	}
	wantUnit := filepath.Join(tmp, ".config", "systemd", "user", DefaultLinuxUnitName)
	if res.UnitPath != wantUnit {
		t.Fatalf("UnitPath = %q, want %q", res.UnitPath, wantUnit)
	}
	if capturedCfg == nil || len(capturedCfg.Arguments) < 3 {
		t.Fatalf("unexpected captured kardianos config: %+v", capturedCfg)
	}
	if !reflect.DeepEqual(fake.recordedOps(), []string{"install", "start"}) {
		t.Fatalf("fresh install ops = %v, want [install start]", fake.recordedOps())
	}
	if len(res.Notes) != 2 {
		t.Fatalf("expected temp-binary + linger notes, got %v", res.Notes)
	}
	if len(removedPaths) != 1 || removedPaths[0] != wantUnit {
		t.Fatalf("expected stale unit check on %s, got %v", wantUnit, removedPaths)
	}

	// Reinstall over already-running service must stop + uninstall + install + start cleanly.
	fake.ops = nil
	res2, err := mgr.install(context.Background(), Config{
		Scope:      ScopeUser,
		Executable: "/usr/local/bin/hyperbot",
		HomeDir:    homeDir,
		WorkDir:    tmp,
	})
	if err != nil {
		t.Fatalf("reinstall failed: %v", err)
	}
	if !res2.Running {
		t.Fatalf("expected running after reinstall: %+v", res2.Status)
	}
	if !reflect.DeepEqual(fake.recordedOps(), []string{"stop", "uninstall", "install", "start"}) {
		t.Fatalf("reinstall ops = %v, want [stop uninstall install start]", fake.recordedOps())
	}
}

func TestManagerInstallRecoversFromCorruptUnitFile(t *testing.T) {
	tmp := t.TempDir()
	unitPath := filepath.Join(tmp, ".config", "systemd", "user", DefaultLinuxUnitName)
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitPath, []byte("WorkingDirectory=\"/bad\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fake := &fakeService{
		platform:     "linux-systemd",
		name:         DefaultLinuxServiceName,
		status:       service.StatusUnknown,
		statusErr:    errors.New("service in failed state"),
		uninstallErr: errors.New("exit status 1"),
	}
	mgr := &serviceManager{
		goos:        "linux",
		platform:    func() string { return "linux-systemd" },
		newService:  func(service.Interface, *service.Config) (service.Service, error) { return fake, nil },
		isRoot:      func() bool { return false },
		resolveUser: func(Scope) (string, string) { return "alice", tmp },
		lookPath:    func(string) (string, error) { return "", os.ErrNotExist },
		runCmd:      func(context.Context, string, ...string) (string, error) { return "", nil },
		removeFile:  os.Remove,
		mkdirAll:    os.MkdirAll,
	}

	res, err := mgr.install(context.Background(), Config{
		Scope:      ScopeUser,
		Executable: "/usr/local/bin/hyperbot",
		HomeDir:    filepath.Join(tmp, ".hyperbot"),
		WorkDir:    tmp,
	})
	if err != nil {
		t.Fatalf("reinstall over corrupt unit failed: %v", err)
	}
	if !res.Running {
		t.Fatalf("expected running after recovery, got %+v", res.Status)
	}
	if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale corrupt unit file to have been removed before Install, stat err=%v", err)
	}
}

func TestManagerLifecycleAndPrivilegeGuards(t *testing.T) {
	fake := &fakeService{
		platform:  "linux-systemd",
		name:      DefaultLinuxServiceName,
		status:    service.StatusUnknown,
		statusErr: service.ErrNotInstalled,
	}
	mgr := &serviceManager{
		goos:        "linux",
		platform:    func() string { return "linux-systemd" },
		newService:  func(service.Interface, *service.Config) (service.Service, error) { return fake, nil },
		isRoot:      func() bool { return false },
		resolveUser: func(Scope) (string, string) { return "alice", "/home/alice" },
		lookPath:    func(string) (string, error) { return "", os.ErrNotExist },
		runCmd:      func(context.Context, string, ...string) (string, error) { return "", nil },
		removeFile:  func(string) error { return os.ErrNotExist },
		mkdirAll:    os.MkdirAll,
	}

	// Non-root system scope must be rejected before invoking OS commands.
	if _, err := mgr.install(context.Background(), Config{Scope: ScopeSystem, HomeDir: "/tmp/hb"}); err == nil || !strings.Contains(err.Error(), "sudo") {
		t.Fatalf("expected sudo privilege error, got %v", err)
	}

	// QueryStatus on not-installed service must succeed with Installed=false.
	st, err := mgr.queryStatus(context.Background(), ScopeUser)
	if err != nil || st.Installed || st.State != "not installed" {
		t.Fatalf("unexpected not-installed status: %+v err=%v", st, err)
	}

	// Start/Stop/Restart on not-installed service must return actionable error.
	if _, err := mgr.start(context.Background(), ScopeUser); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("expected not-installed error from start, got %v", err)
	}
	// Uninstall on not-installed service is idempotent.
	if st, err := mgr.uninstall(context.Background(), ScopeUser); err != nil || st.Installed {
		t.Fatalf("expected idempotent uninstall, got %+v err=%v", st, err)
	}

	// Stopped service: Restart should call Start (safe on Windows/macOS), Stop is idempotent.
	fake.status = service.StatusStopped
	fake.statusErr = nil
	if st, err := mgr.stop(context.Background(), ScopeUser); err != nil || st.Running {
		t.Fatalf("idempotent stop failed: %+v err=%v", st, err)
	}
	if len(fake.recordedOps()) != 0 {
		t.Fatalf("expected no stop call when already stopped, got %v", fake.recordedOps())
	}

	if st, err := mgr.restart(context.Background(), ScopeUser); err != nil || !st.Running {
		t.Fatalf("restart from stopped failed: %+v err=%v", st, err)
	}
	if !reflect.DeepEqual(fake.recordedOps(), []string{"start"}) {
		t.Fatalf("restart from stopped ops = %v, want [start]", fake.recordedOps())
	}

	// Running service: Start is idempotent, Restart calls Restart, Uninstall calls Stop then Uninstall.
	fake.ops = nil
	if st, err := mgr.start(context.Background(), ScopeUser); err != nil || !st.Running {
		t.Fatalf("idempotent start failed: %+v err=%v", st, err)
	}
	if len(fake.recordedOps()) != 0 {
		t.Fatalf("expected no start call when already running, got %v", fake.recordedOps())
	}

	if st, err := mgr.restart(context.Background(), ScopeUser); err != nil || !st.Running {
		t.Fatalf("restart from running failed: %+v err=%v", st, err)
	}
	if !reflect.DeepEqual(fake.recordedOps(), []string{"restart"}) {
		t.Fatalf("restart from running ops = %v, want [restart]", fake.recordedOps())
	}

	fake.ops = nil
	if st, err := mgr.uninstall(context.Background(), ScopeUser); err != nil || st.Installed {
		t.Fatalf("uninstall running failed: %+v err=%v", st, err)
	}
	if !reflect.DeepEqual(fake.recordedOps(), []string{"stop", "uninstall"}) {
		t.Fatalf("uninstall running ops = %v, want [stop uninstall]", fake.recordedOps())
	}

	// Failed state is reported gracefully in QueryStatus instead of returning an error.
	fake.status = service.StatusUnknown
	fake.statusErr = errors.New("service in failed state")
	st, err = mgr.queryStatus(context.Background(), ScopeUser)
	if err != nil || !st.Installed || st.Running || st.State != "failed" {
		t.Fatalf("unexpected failed-state status: %+v err=%v", st, err)
	}
}

func TestServiceProgramStartStopAndErrorPropagation(t *testing.T) {
	t.Run("startup error fails Start immediately", func(t *testing.T) {
		boom := errors.New("bind failed")
		prg := newServiceProgram("linux", func(ctx context.Context, onReady func()) error {
			return boom
		})
		if err := prg.Start(nil); !errors.Is(err, boom) {
			t.Fatalf("Start err = %v, want %v", err, boom)
		}
	})

	t.Run("ready then graceful Stop waits for cleanup", func(t *testing.T) {
		cleaned := make(chan struct{})
		prg := newServiceProgram("linux", func(ctx context.Context, onReady func()) error {
			onReady()
			<-ctx.Done()
			time.Sleep(15 * time.Millisecond)
			close(cleaned)
			return nil
		})
		if err := prg.Start(nil); err != nil {
			t.Fatalf("Start err = %v", err)
		}
		if err := prg.Stop(nil); err != nil {
			t.Fatalf("Stop err = %v", err)
		}
		select {
		case <-cleaned:
		default:
			t.Fatal("Stop returned before daemon cleanup finished")
		}
	})

	t.Run("post-ready crash unblocks Unix RunWait and propagates error", func(t *testing.T) {
		crashErr := errors.New("adapter crashed")
		err := runUnderServiceManager("linux", DefaultLinuxServiceName, func(ctx context.Context, onReady func()) error {
			onReady()
			time.Sleep(15 * time.Millisecond)
			return crashErr
		}, func(i service.Interface, c *service.Config) (service.Service, error) {
			runWait, _ := c.Option["RunWait"].(func())
			return &fakeService{
				platform: "linux-systemd",
				name:     c.Name,
				runFunc: func() error {
					if err := i.Start(nil); err != nil {
						return err
					}
					runWait()
					return i.Stop(nil)
				},
			}, nil
		})
		if !errors.Is(err, crashErr) {
			t.Fatalf("runUnderServiceManager err = %v, want %v", err, crashErr)
		}
	})

	t.Run("post-ready crash on Windows triggers self-Stop", func(t *testing.T) {
		crashErr := errors.New("windows runtime failure")
		stopCalled := make(chan struct{}, 1)
		fake := &fakeService{
			platform: "windows-service",
			name:     DefaultWindowsServiceName,
			onStop: func() {
				select {
				case stopCalled <- struct{}{}:
				default:
				}
			},
		}
		prg := newServiceProgram("windows", func(ctx context.Context, onReady func()) error {
			onReady()
			time.Sleep(15 * time.Millisecond)
			return crashErr
		})
		if err := prg.Start(fake); err != nil {
			t.Fatalf("Start err = %v", err)
		}
		select {
		case <-stopCalled:
		case <-time.After(time.Second):
			t.Fatal("expected Windows self-Stop to be triggered on post-ready exit")
		}
		if err := prg.Shutdown(fake); !errors.Is(err, crashErr) {
			t.Fatalf("Shutdown err = %v, want %v", err, crashErr)
		}
	})
}
