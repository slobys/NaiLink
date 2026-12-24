// SPDX-License-Identifier: AGPL-3.0-only
package dae

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/daeuniverse/dae-wing/routercore"
	daeConfig "github.com/daeuniverse/dae/config"
	"github.com/daeuniverse/dae/control"
	"github.com/daeuniverse/dae/pkg/config_parser"
	"github.com/sirupsen/logrus"
	"github.com/vishvananda/netlink"
)

type coreFakeSession struct {
	live              *int
	readyErr, stopErr error
	done              chan error
	stopped           bool
}

func TestRouterCoreFailedStateAfterReboot(t *testing.T) {
	for _, scenario := range []string{"sing-box", "mihomo", "not-ready", "api-only", "rollback-history"} {
		t.Run(scenario, func(t *testing.T) {
			conf, dirs := coreFixtureConfig(t)
			state := routercore.State{Current: "mihomo", Previous: "sing-box", Mode: "tproxy", PreviousMode: "tun", Phase: "failed", Code: "core_cleanup_failed", Running: true}
			if scenario == "sing-box" {
				state.Current, state.Previous = state.Previous, state.Current
			}
			if scenario == "rollback-history" {
				state.Phase, state.Code = "rolled_back", "core_startup_rolled_back"
			}
			if err := routercore.SaveState(dirs[0], state); err != nil {
				t.Fatal(err)
			}
			m := &routerCoreManager{root: dirs[0], conf: conf, state: state, dry: scenario == "api-only"}
			live := 0
			m.factory = func(context.Context, string, *daeConfig.Config) (routerCoreSession, error) {
				live++
				s := &coreFakeSession{live: &live, done: make(chan error)}
				if scenario == "not-ready" {
					s.readyErr = errors.New("core_not_ready")
				}
				return s, nil
			}
			_, result, err := m.startInitial(state, conf)
			saved, readErr := routercore.ReadState(dirs[0])
			if readErr != nil {
				t.Fatal(readErr)
			}
			if scenario == "not-ready" {
				if err == nil || live != 0 || saved != state {
					t.Fatalf("failed startup lost prior failure: %+v %v", saved, err)
				}
				return
			}
			want := state
			if scenario == "mihomo" || scenario == "sing-box" {
				want.Phase, want.Code = "stable", "core_restarted"
			}
			if err != nil || live != 1 || result != want || saved != want || m.state != want {
				t.Fatalf("reboot state: %+v saved: %+v want: %+v err: %v", result, saved, want, err)
			}
		})
	}
}

func TestRouterCoreStartupBudgetIncludesNativePreparation(t *testing.T) {
	for _, core := range []string{"dae", "sing-box", "mihomo"} {
		t.Run(core, func(t *testing.T) {
			conf, dirs := coreFixtureConfig(t)
			live := 0
			m := &routerCoreManager{root: dirs[0], conf: conf}
			m.factory = func(ctx context.Context, _ string, _ *daeConfig.Config) (routerCoreSession, error) {
				deadline, ok := ctx.Deadline()
				remaining := time.Until(deadline)
				if !ok || remaining < 80*time.Second || remaining > 90*time.Second {
					t.Fatalf("large rule preparation has no bounded verification budget: %v", remaining)
				}
				live++
				return &coreFakeSession{live: &live, done: make(chan error)}, nil
			}
			session, err := m.start(context.Background(), core, conf)
			if err != nil {
				t.Fatal(err)
			}
			if err = routerStopSession(session); err != nil || live != 0 {
				t.Fatal("session cleanup failed", err)
			}
		})
	}
}

type coreDeadlineSession struct {
	coreFakeSession
	cancel         context.CancelFunc
	cleanupContext error
}

func (s *coreDeadlineSession) Ready(context.Context) error {
	// Startup succeeds just as its transaction deadline is cancelled.
	s.cancel()
	return nil
}

func (s *coreDeadlineSession) Stop(ctx context.Context) error {
	s.cleanupContext = ctx.Err()
	if s.cleanupContext != nil {
		return s.cleanupContext
	}
	return s.coreFakeSession.Stop(ctx)
}

func TestRouterCoreCancelledReadyCannotCommitLiveSession(t *testing.T) {
	conf, dirs := coreFixtureConfig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	live := 0
	session := &coreDeadlineSession{coreFakeSession: coreFakeSession{live: &live, done: make(chan error)}, cancel: cancel}
	m := &routerCoreManager{root: dirs[0], conf: conf}
	m.factory = func(context.Context, string, *daeConfig.Config) (routerCoreSession, error) {
		live++
		return session, nil
	}
	active, err := m.start(ctx, "sing-box", conf)
	if !errors.Is(err, context.Canceled) || active != nil || live != 0 || !session.stopped || session.cleanupContext != nil {
		t.Fatalf("cancelled startup committed or cleanup reused the expired context: active=%v live=%d stopped=%v cleanup=%v error=%v", active != nil, live, session.stopped, session.cleanupContext, err)
	}
}

func TestRouterCoreOldOptionalVersionRecoversAfterSameCoreRestart(t *testing.T) {
	for _, previous := range []string{"dae", "sing-box", ""} {
		t.Run(previous, func(t *testing.T) {
			conf, dirs := coreFixtureConfig(t)
			key := restartConfigKey(conf)
			live := 0
			m := &routerCoreManager{root: dirs[0], conf: conf, dirs: dirs}
			m.factory = func(_ context.Context, name string, candidate *daeConfig.Config) (routerCoreSession, error) {
				if restartConfigKey(candidate) != key {
					t.Fatal("changed running configuration during migration")
				}
				if name == "sing-box" {
					return nil, errors.New("singbox_version_mismatch")
				}
				live++
				return &coreFakeSession{live: &live, done: make(chan error)}, nil
			}
			_, state, err := m.startInitial(routercore.State{Current: "sing-box", Previous: previous, Phase: "stable", Running: true}, conf)
			if err != nil || state.Current != "dae" || state.Code != "core_startup_rolled_back" || live != 1 {
				t.Fatal(state, live, err)
			}
			saved, err := routercore.ReadState(dirs[0])
			if err != nil || saved.Current != "dae" || key != restartConfigKey(conf) {
				t.Fatal("migration was not safely persisted", err)
			}
		})
	}
}

func TestRouterCoreRandomRedirectTableOwnership(t *testing.T) {
	_, loop, _ := net.ParseCIDR("127.0.0.1/32")
	owner := routerCoreNetworkOwner{BaselineTables: []int{254, 255, 70000}}
	routes := []netlink.Route{{Table: 70000, Type: 2, Dst: loop}, {Table: 80000, Type: 2, Dst: loop}}
	table, err := routerRedirectTable(owner, routes)
	if err != nil || table != 80000 {
		t.Fatal(table, err)
	}
	owner.RedirectTable = 80000
	if table, err = routerRedirectTable(owner, nil); err != nil || table != 80000 {
		t.Fatal("lost recorded ownership after native cleanup removed routes", table, err)
	}
	_, foreign, _ := net.ParseCIDR("10.0.0.0/8")
	if _, err = routerRedirectTable(owner, []netlink.Route{{Table: 80000, Type: 1, Dst: foreign}}); err == nil {
		t.Fatal("accepted foreign routes in recorded table")
	}
}

func TestRouterCoreOldBootOwnerNeverTouchesReusedPID(t *testing.T) {
	root := t.TempDir()
	oldInclude := routerCoreFW4Include
	routerCoreFW4Include = filepath.Join(root, "missing-include")
	defer func() { routerCoreFW4Include = oldInclude }()
	owner := routerCoreNetworkOwner{Config: filepath.Join(routerCoreRuntimeDir, "active-fixture", "config.json"), PID: os.Getpid(), Started: routerProcessStart(os.Getpid()), BootID: "previous-boot", RedirectTable: 999999}
	data, _ := json.Marshal(owner)
	if err := routercore.Write(routerOwnerPath(root), data); err != nil {
		t.Fatal(err)
	}
	if err := routerRecoverSingboxNetwork(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(routerOwnerPath(root)); !os.IsNotExist(err) {
		t.Fatal("old boot claim retained", err)
	}
}

func TestRouterCoreExitedSessionRecoversWithoutEditingConfig(t *testing.T) {
	conf, dirs := coreFixtureConfig(t)
	key := restartConfigKey(conf)
	log := logrus.New()
	log.SetOutput(io.Discard)
	m := &routerCoreManager{root: dirs[0], conf: conf, log: log, state: routercore.State{Current: "sing-box", Phase: "stable"}}
	live := 0
	m.factory = func(context.Context, string, *daeConfig.Config) (routerCoreSession, error) {
		live++
		return &coreFakeSession{live: &live, done: make(chan error)}, nil
	}
	if err := m.recoverExited(); err != nil {
		t.Fatal(err)
	}
	if m.state.Code != "core_restarted" || m.state.Current != "sing-box" || live != 1 || key != restartConfigKey(conf) {
		t.Fatal(m.state)
	}
}

func TestRouterCoreInterruptedCrashRecoveryKeepsCurrentMode(t *testing.T) {
	for _, mode := range []string{"tun", "tproxy"} {
		t.Run(mode, func(t *testing.T) {
			conf, dirs := coreFixtureConfig(t)
			previousMode := "tun"
			if mode == "tun" {
				previousMode = "tproxy"
			}
			key := restartConfigKey(conf)
			log := logrus.New()
			log.SetOutput(io.Discard)
			m := &routerCoreManager{root: dirs[0], conf: conf, log: log, state: routercore.State{Current: "sing-box", Previous: "mihomo", Mode: mode, PreviousMode: previousMode, Phase: "stable"}}
			live := 0
			m.factory = func(ctx context.Context, name string, c *daeConfig.Config) (routerCoreSession, error) {
				// This is the durable snapshot a second process would see if power
				// were lost while the replacement is starting.
				pending, err := routercore.ReadState(dirs[0])
				if err != nil || pending.Previous != name || pending.PreviousMode != mode || pending.TargetMode != mode || routerMode(ctx) != mode || restartConfigKey(c) != key {
					t.Fatalf("interrupted recovery would restore a different mode: %+v, %v", pending, err)
				}
				live++
				return &coreFakeSession{live: &live, done: make(chan error)}, nil
			}
			if err := m.recoverExited(); err != nil {
				t.Fatal(err)
			}
			saved, err := routercore.ReadState(dirs[0])
			if err != nil || saved.Mode != mode || saved.PreviousMode != mode || saved.TargetMode != "" || saved.Target != "" || saved.Phase != "stable" || live != 1 || restartConfigKey(conf) != key {
				t.Fatalf("recovery did not retain the active mode: %+v, %v", saved, err)
			}
		})
	}
}

func (s *coreFakeSession) Reload(*ReloadMessage) error { return nil }
func (s *coreFakeSession) Ready(context.Context) error { return s.readyErr }
func (s *coreFakeSession) Done() <-chan error          { return s.done }
func (s *coreFakeSession) Stop(context.Context) error {
	if s.stopErr != nil {
		return s.stopErr
	}
	if !s.stopped {
		*s.live--
		s.stopped = true
	}
	return nil
}
func TestRouterCoreTransactionalSwitch(t *testing.T) {
	for _, scenario := range []string{"success", "not_ready", "rollback_fails", "cleanup_fails", "old_stop_fails"} {
		t.Run(scenario, func(t *testing.T) {
			conf, dirs := coreFixtureConfig(t)
			original := restartConfigKey(conf)
			root := dirs[0]
			database := filepath.Join(root, "wing.db")
			if err := os.WriteFile(database, []byte("node-and-config-sentinel"), 0600); err != nil {
				t.Fatal(err)
			}
			live, starts := 1, 0
			old := &coreFakeSession{live: &live, done: make(chan error)}
			if scenario == "old_stop_fails" {
				old.stopErr = errors.New("refuse stop")
			}
			log := logrus.New()
			log.SetOutput(io.Discard)
			m := &routerCoreManager{root: root, conf: conf, dirs: dirs, log: log, state: routercore.State{Current: "dae", Phase: "stable"}, phase: "ready", active: old}
			m.factory = func(_ context.Context, name string, _ *daeConfig.Config) (routerCoreSession, error) {
				starts++
				if live != 0 {
					t.Fatal("two cores took network ownership")
				}
				s := &coreFakeSession{live: &live, done: make(chan error)}
				live++
				if name == "sing-box" && scenario != "success" {
					s.readyErr = errors.New("startup failed")
					if scenario == "cleanup_fails" {
						s.stopErr = errors.New("cleanup failed")
					}
				}
				if name == "dae" && scenario == "rollback_fails" {
					s.readyErr = errors.New("old core also fails")
				}
				return s, nil
			}
			err := m.switchPrepared(context.Background(), "sing-box")
			switch scenario {
			case "success":
				if err != nil || m.state.Current != "sing-box" || live != 1 {
					t.Fatal(m.state, live, err)
				}
				if err = m.switchPrepared(context.Background(), "dae"); err != nil || m.state.Current != "dae" || live != 1 {
					t.Fatal(m.state, err)
				}
			case "not_ready":
				if err == nil || err.Error() != "core_rolled_back" || m.state.Current != "dae" || m.state.Phase != "rolled_back" || live != 1 {
					t.Fatal(m.state, live, err)
				}
			case "rollback_fails":
				if err == nil || err.Error() != "core_rollback_failed" || m.state.Phase != "rollback_failed" || live != 0 {
					t.Fatal(m.state, live, err)
				}
			case "cleanup_fails":
				if err == nil || err.Error() != "core_cleanup_failed" || starts != 1 {
					t.Fatal("started old core despite uncertain cleanup", starts, err)
				}
			case "old_stop_fails":
				if err == nil || starts != 0 {
					t.Fatal("started new core despite a live previous core")
				}
			}
			if original != restartConfigKey(conf) {
				t.Fatal("changed current configuration")
			}
			if data, _ := os.ReadFile(database); string(data) != "node-and-config-sentinel" {
				t.Fatal("modified database")
			}
			if data, err := routercore.Read(filepath.Join(routercore.Root(root), "previous.gob"), coreSnapshotLimit); err != nil || len(data) == 0 {
				t.Fatal("lost recovery snapshot", err)
			}
		})
	}
}
func TestRouterCoreActiveUpdate(t *testing.T) {
	for _, engine := range []string{"sing-box", "mihomo"} {
		for _, scenario := range []string{"ready", "startup_failed", "config_rejected", "interrupted"} {
			t.Run(engine+"/"+scenario, func(t *testing.T) {
				fixtureConf, dirs := coreFixtureConfig(t)
				root := dirs[0]
				private := filepath.Join(root, "binary")
				if err := routercore.PrivateDir(private); err != nil {
					t.Fatal(err)
				}
				binary := filepath.Join(private, engine)
				oldSB, oldMH, oldRuntime := routerSingBoxBinary, routerMihomoBinary, routerCoreRuntimeDir
				routerSingBoxBinary, routerMihomoBinary = binary, binary
				routerCoreRuntimeDir = filepath.Join(root, "private-runtime")
				t.Cleanup(func() { routerSingBoxBinary, routerMihomoBinary, routerCoreRuntimeDir = oldSB, oldMH, oldRuntime })
				const operation = "abcdef012345abcdef012345"
				const version = "2.0.1-nailink.1"
				candidate := routercore.CoreUpdateCandidate(binary, operation)
				header := "sing-box version " + version
				if engine == "mihomo" {
					header = "Mihomo Meta v" + version + " linux"
				}
				download := "#!/bin/sh\nif [ \"$1\" = version ] || [ \"$1\" = -v ]; then echo '" + header + "'; exit 0; fi\nexit 1\n"
				originalReceipt := []byte(`{"old":"receipt"}`)
				db := filepath.Join(root, "wing.db")
				for name, data := range map[string]string{binary: "previous executable", candidate: download, db: "existing data"} {
					if err := os.WriteFile(name, []byte(data), 0700); err != nil {
						t.Fatal(err)
					}
				}
				if err := routercore.Write(routercore.ReceiptPath(binary), originalReceipt); err != nil {
					t.Fatal(err)
				}
				hash, err := routercore.BinarySHA256(candidate)
				if err != nil {
					t.Fatal(err)
				}
				receipt, _ := json.Marshal(routercore.CoreReceipt{Engine: engine, Version: version, SHA256: hash, MinAdapter: routercore.AdapterRevision, MaxAdapter: routercore.AdapterRevision})
				if err = routercore.Write(routercore.ReceiptPath(candidate), receipt); err != nil {
					t.Fatal(err)
				}
				state := routercore.State{Current: engine, Mode: "tproxy", Previous: "dae", Phase: "stable"}
				if scenario == "interrupted" {
					if err = routercore.BackupCoreBinary(binary, operation); err != nil {
						t.Fatal(err)
					}
					if err = activateStagedCore(binary, operation); err != nil {
						t.Fatal(err)
					}
					for range 2 {
						if err = routercore.RestoreCoreBinary(binary, operation); err != nil {
							t.Fatal(err)
						}
					}
				} else {
					conf := EmptyConfig
					if scenario == "config_rejected" {
						conf = fixtureConf
					}
					live, starts := 1, 0
					old := &coreFakeSession{live: &live, done: make(chan error)}
					log := logrus.New()
					log.SetOutput(io.Discard)
					manager := &routerCoreManager{root: root, conf: conf, dirs: dirs, log: log, state: state, phase: "ready", active: old}
					manager.factory = func(ctx context.Context, target string, c *daeConfig.Config) (routerCoreSession, error) {
						if live != 0 || target != engine || c != conf || routerMode(ctx) != "tproxy" {
							t.Fatal("changed engine, network ownership, configuration or capture mode")
						}
						starts++
						live++
						fake := &coreFakeSession{live: &live, done: make(chan error)}
						if scenario == "startup_failed" && starts == 1 {
							fake.readyErr = errors.New("core_connectivity_failed")
						}
						return fake, nil
					}
					err = manager.switchWithUpdate(context.Background(), engine, true, operation)
					switch scenario {
					case "ready":
						if err != nil || starts != 1 {
							t.Fatal(starts, err)
						}
					case "startup_failed":
						if err == nil || err.Error() != "core_rolled_back" || starts != 2 {
							t.Fatal(starts, err)
						}
					case "config_rejected":
						if err == nil || err.Error() != "core_update_config_rejected" || old.stopped || starts != 0 {
							t.Fatal(starts, err)
						}
					}
					saved, readErr := routercore.ReadState(root)
					if readErr != nil || saved.Current != engine || saved.Mode != "tproxy" || saved.Previous != "dae" || saved.UpdatingBinary || live != 1 {
						t.Fatal(saved, live, readErr)
					}
				}
				wantBinary, wantReceipt := "previous executable", originalReceipt
				if scenario == "ready" {
					wantBinary, wantReceipt = download, receipt
				}
				if data, _ := os.ReadFile(binary); string(data) != wantBinary {
					t.Fatal("incorrect executable after transaction")
				}
				if data, _ := os.ReadFile(routercore.ReceiptPath(binary)); string(data) != string(wantReceipt) {
					t.Fatal("incorrect receipt after transaction")
				}
				if data, _ := os.ReadFile(db); string(data) != "existing data" {
					t.Fatal("updated user data")
				}
			})
		}
	}
}

func TestRouterCoreInterruptedSwitchRestoresPreviousSelection(t *testing.T) {
	conf, dirs := coreFixtureConfig(t)
	root := dirs[0]
	snapshot, err := conf.Marshal(2)
	if err != nil {
		t.Fatal(err)
	}
	if err = routercore.Write(filepath.Join(routercore.Root(root), "previous.dae"), snapshot); err != nil {
		t.Fatal(err)
	}
	if err = routercore.SaveState(root, routercore.State{Current: "dae", Previous: "dae", Target: "sing-box", Phase: "switching", Running: true}); err != nil {
		t.Fatal(err)
	}
	if err = InitializeRouterCores(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		routerCoreGlobal.Lock()
		defer routerCoreGlobal.Unlock()
		if routerCoreGlobal.lock != nil {
			_ = routerCoreGlobal.lock.Close()
		}
		routerCoreGlobal.lock = nil
		routerCoreGlobal.root = ""
		routerCoreGlobal.recovered = nil
		routerCoreGlobal.manager = nil
	})
	if !RouterCoreRecovered() {
		t.Fatal("startup lost incomplete transaction")
	}
	state, err := routercore.ReadState(root)
	if err != nil || state.Current != "dae" || state.Target != "sing-box" {
		t.Fatal("committed target before a ready core", state, err)
	}
	if _, err = routerCoreManagerLock(root); err == nil {
		t.Fatal("allowed two managers for one configuration")
	}
}

func TestRouterCoreRecoveryPreservesLongRuleAndPolicy(t *testing.T) {
	conf, dirs := coreFixtureConfig(t)
	root := dirs[0]
	match := &config_parser.Function{Name: "domain"}
	for _, suffix := range []string{"one.invalid", "two.invalid", "three.invalid", "four.invalid", "five.invalid", "six.invalid", "seven.invalid"} {
		match.Params = append(match.Params, &config_parser.Param{Key: "suffix", Val: suffix})
	}
	conf.Routing.Rules = append(conf.Routing.Rules, &config_parser.RoutingRule{AndFunctions: []*config_parser.Function{match}, Outbound: config_parser.Function{Name: "direct"}})
	conf.Group[0].Policy = []*config_parser.Function{{Name: "fixed", Params: []*config_parser.Param{{Val: "0"}}}}
	if err := writeRouterCoreSnapshot(root, conf); err != nil {
		t.Fatal(err)
	}
	restored, err := readRouterCoreSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restored.Routing.Rules, conf.Routing.Rules) || !reflect.DeepEqual(restored.Group[0].Policy, conf.Group[0].Policy) || !reflect.DeepEqual(restored.Node, conf.Node) {
		t.Fatal("recovery changed routing, policy, or node data")
	}
}

// This exercises the real daemon entry path, stopping before any kernel or
// namespace work: embedded subscriptions are rejected by newControlPlane.
func TestRouterDaeStartupRetainsCauseWithoutConsumingDone(t *testing.T) {
	conf := *EmptyConfig
	conf.Subscription = []daeConfig.KeyableString{"https://fixture.invalid/private-token"}
	conf.Global.DisableWaitingNetwork = true
	log := logrus.New()
	log.SetOutput(io.Discard)
	session := newRouterDaeSession(log, &conf, []string{t.TempDir()}, true, false)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := session.Ready(ctx)
	if err == nil || err.Error() != "core_start_failed" || errors.Unwrap(err) == nil {
		t.Fatalf("startup cause was discarded or exposed: %v", err)
	}
	select {
	case original := <-session.Done():
		if original == nil || !errors.Is(err, original) {
			t.Fatal("readiness consumed or changed the daemon completion error")
		}
	default:
		t.Fatal("readiness consumed the daemon completion event")
	}
	if err := session.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRouterDaeDryReadinessExitsBeforeCallback(t *testing.T) {
	session := &routerDaeSession{reload: make(chan *ReloadMessage), exit: make(chan struct{}), dry: true, conf: EmptyConfig}
	go func() {
		<-session.reload
		close(session.exit)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	err := session.Ready(ctx)
	if err == nil || err.Error() != "core_start_failed" || time.Since(started) > time.Second {
		t.Fatalf("exit after accepting reload was not reported promptly: %v", err)
	}
}

func TestRouterDaeStartupDiagnosticsAreSafe(t *testing.T) {
	secret := "socks5://private-user:private-password@private.example/secret-token"
	for _, test := range []struct {
		name          string
		cause         error
		stage, reason string
	}{
		{"namespace", fmt.Errorf("failed to setup dae netns: %s: %w", secret, syscall.EPERM), "namespace_setup", "permission_denied"},
		{"bpf", fmt.Errorf("load eBPF objects: %s: %w", secret, syscall.ENOMEM), "ebpf_load", "out_of_memory"},
		{"listener", &routerDaeRunError{stage: "listen", err: fmt.Errorf("%s: %w", secret, syscall.EADDRINUSE)}, "listen", "address_in_use"},
		{"node DNS", &routerDaeRunError{stage: "node_dns", err: errors.New(secret)}, "node_dns", "startup_failed"},
		{"unknown", errors.New(secret), "daemon", "startup_failed"},
		{"filesystem", &os.PathError{Op: "mkdir", Path: "/private/secret-path", Err: syscall.EROFS}, "filesystem", "read_only_filesystem"},
		{"untrusted stage", &routerDaeRunError{stage: secret, err: errors.New(secret)}, "daemon", "startup_failed"},
		{"clean early exit", nil, "daemon", "unexpected_exit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			log := logrus.New()
			log.SetOutput(&output)
			log.SetFormatter(&logrus.JSONFormatter{})
			live := 1
			failure := &routerDaeRunError{stage: "daemon", err: test.cause}
			session := &coreFakeSession{live: &live, done: make(chan error), readyErr: failure}
			manager := &routerCoreManager{log: log, factory: func(context.Context, string, *daeConfig.Config) (routerCoreSession, error) {
				return session, nil
			}}
			_, err := manager.start(context.Background(), "dae", EmptyConfig)
			if err != failure || err.Error() != "core_start_failed" || live != 0 || !session.stopped {
				t.Fatal("startup failure changed return or cleanup semantics", err)
			}
			if test.cause != nil && !errors.Is(err, test.cause) {
				t.Fatal("internal startup cause lost")
			}
			var fields map[string]any
			if err := json.Unmarshal(output.Bytes(), &fields); err != nil {
				t.Fatal(err)
			}
			if fields["stage"] != test.stage || fields["reason"] != test.reason || strings.Contains(output.String(), "private") || strings.Contains(output.String(), "secret") {
				t.Fatalf("incorrect or unsafe diagnostic: %s", output.String())
			}
		})
	}
}

func TestRouterDaeExitedSessionNeverReportsReady(t *testing.T) {
	routerLifecycleMu.Lock()
	old, serving, configured := currentControlPlane.Load(), routerServingPlane, routerConfigured
	routerLifecycleMu.Unlock()
	t.Cleanup(func() {
		routerLifecycleMu.Lock()
		defer routerLifecycleMu.Unlock()
		currentControlPlane.Store(old)
		routerServingPlane, routerConfigured = serving, configured
	})
	routerPublishControlPlane(new(control.ControlPlane), EmptyConfig)
	if !readRouterDaeReadiness(false).Ready {
		t.Fatal("fixture must offer stale global readiness")
	}
	for _, dry := range []bool{false, true} {
		session := &routerDaeSession{reload: make(chan *ReloadMessage), exit: make(chan struct{}), dry: dry, conf: EmptyConfig}
		close(session.exit)
		err := session.Ready(context.Background())
		if err == nil || err.Error() != "core_start_failed" {
			t.Fatal("exited session reported ready", err)
		}
	}
}

func TestRouterDaeRuntimeExitLogsOnlySafeDiagnostics(t *testing.T) {
	var output bytes.Buffer
	log := logrus.New()
	log.SetOutput(&output)
	log.SetFormatter(&logrus.JSONFormatter{})
	manager := &routerCoreManager{log: log}
	secret := "socks5://private-user:private-password@private.example/secret-token"
	manager.logDaeExit(nil)
	manager.logDaeExit(errors.New(secret))
	if output.Len() != 0 {
		t.Fatal("untyped runtime completion logged arbitrary error text")
	}
	manager.logDaeExit(&routerDaeRunError{stage: "listen", err: fmt.Errorf("%s: %w", secret, syscall.EADDRINUSE)})
	var fields map[string]any
	if err := json.Unmarshal(output.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	if fields["msg"] != "Active core exited" || fields["stage"] != "listen" || fields["reason"] != "address_in_use" || strings.Contains(output.String(), "private") || strings.Contains(output.String(), "secret") {
		t.Fatalf("incorrect or unsafe runtime diagnostic: %s", output.String())
	}
}
