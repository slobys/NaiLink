// SPDX-License-Identifier: AGPL-3.0-only
package dae

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/daeuniverse/dae-wing/routercore"
	daeConfig "github.com/daeuniverse/dae/config"
	"github.com/daeuniverse/dae/pkg/config_parser"
	"github.com/mohae/deepcopy"
	"github.com/sirupsen/logrus"
)

// A session owns all resources created by one active core. The manager never
// imports db: switching cannot rewrite nodes, subscriptions or selected config.
type routerCoreSession interface {
	Reload(*ReloadMessage) error
	Ready(context.Context) error
	Stop(context.Context) error
	Done() <-chan error
}
type routerCoreSwitch struct {
	Target, Revision, Operation, Mode string
	Update                            bool
}

func routerCoreBinary(name string) string {
	if name == "mihomo" {
		return routerMihomoBinary
	}
	return routerSingBoxBinary
}

type routerCoreManager struct {
	mu        sync.RWMutex
	root      string
	log       *logrus.Logger
	dirs      []string
	dry       bool
	conf      *daeConfig.Config
	state     routercore.State
	active    routerCoreSession
	phase     string
	factory   func(context.Context, string, *daeConfig.Config) (routerCoreSession, error)
	preflight func(context.Context, string) error
}

var routerCoreGlobal struct {
	sync.RWMutex
	manager   *routerCoreManager
	recovered *daeConfig.Config
	root      string
	lock      *os.File
}

const coreSnapshotLimit = 16 << 20

func init() {
	// Group policies and fallbacks are interface values with these concrete types.
	gob.Register(&config_parser.Function{})
	gob.Register([]*config_parser.Function{})
}

func writeRouterCoreSnapshot(root string, conf *daeConfig.Config) error {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(conf); err != nil {
		return err
	}
	if buf.Len() > coreSnapshotLimit {
		return errors.New("core_snapshot_failed")
	}
	return routercore.Write(filepath.Join(routercore.Root(root), "previous.gob"), buf.Bytes())
}

func readRouterCoreSnapshot(root string) (*daeConfig.Config, error) {
	dir := routercore.Root(root)
	data, err := routercore.Read(filepath.Join(dir, "previous.gob"), coreSnapshotLimit)
	if err == nil {
		var conf daeConfig.Config
		if gob.NewDecoder(bytes.NewReader(data)).Decode(&conf) != nil {
			return nil, errors.New("core_recovery_snapshot_invalid")
		}
		return &conf, nil
	}
	if !os.IsNotExist(err) {
		return nil, errors.New("core_recovery_snapshot_invalid")
	}
	data, err = routercore.Read(filepath.Join(dir, "previous.dae"), coreSnapshotLimit)
	if err != nil {
		return nil, errors.New("core_recovery_snapshot_missing")
	}
	sections, err := config_parser.Parse(string(data))
	if err == nil {
		var conf *daeConfig.Config
		if conf, err = daeConfig.New(sections); err == nil {
			return conf, nil
		}
	}
	return nil, errors.New("core_recovery_snapshot_invalid")
}

func InitializeRouterCores(root string) error {
	lock, err := routerCoreManagerLock(root)
	if err != nil {
		return err
	}
	success := false
	defer func() {
		if !success {
			lock.Close()
		}
	}()
	state, err := routercore.ReadState(root)
	if err != nil {
		return err
	}
	if state.UpdatingBinary {
		if err = routercore.RestoreCoreBinary(routerCoreBinary(state.Previous), state.Operation); err != nil {
			return errors.New("core_rollback_failed")
		}
	}
	if err = routerRecoverSingboxNetwork(root); err != nil {
		return err
	}
	var recovered *daeConfig.Config
	if state.Phase == "switching" || state.Phase == "rollback_failed" {
		if state.Running {
			recovered, err = readRouterCoreSnapshot(root)
			if err != nil {
				return err
			}
		} else {
			recovered = EmptyConfig
		}
	}
	routerCoreGlobal.Lock()
	routerCoreGlobal.root = root
	routerCoreGlobal.recovered = recovered
	routerCoreGlobal.lock = lock
	routerCoreGlobal.Unlock()
	success = true
	return nil
}
func RouterCoreRecovered() bool {
	routerCoreGlobal.RLock()
	defer routerCoreGlobal.RUnlock()
	return routerCoreGlobal.recovered != nil
}
func currentRouterCoreManager() *routerCoreManager {
	routerCoreGlobal.RLock()
	defer routerCoreGlobal.RUnlock()
	return routerCoreGlobal.manager
}
func RouterCoreName() string {
	m := currentRouterCoreManager()
	if m == nil {
		return "dae"
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.state.Current
}
func RouterCoreStatus() string {
	m := currentRouterCoreManager()
	if m == nil {
		return `{"current":"dae","phase":"starting"}`
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var memory *routerCoreMemory
	if m.phase == "ready" {
		memory = routerCoreResidentMemory(m.active, m.state.Current)
	}
	data, _ := json.Marshal(struct {
		routercore.State
		Runtime string            `json:"runtime"`
		Dry     bool              `json:"api_only"`
		Memory  *routerCoreMemory `json:"memory,omitempty"`
	}{m.state, m.phase, m.dry, memory})
	return string(data)
}
func RouterCorePlan(ctx context.Context, target string, mode ...string) routercore.Plan {
	m := currentRouterCoreManager()
	if m == nil {
		return routercore.Plan{Target: target, Problems: []string{"core_starting"}}
	}
	return m.plan(ctx, target, mode...)
}
func (m *routerCoreManager) plan(ctx context.Context, target string, modes ...string) routercore.Plan {
	m.mu.RLock()
	conf := m.conf
	current := m.state.Current
	phase := m.phase
	currentMode := routercore.CoreMode(m.state.Mode)
	m.mu.RUnlock()
	mode := currentMode
	if len(modes) > 0 {
		mode = routercore.CoreMode(modes[0])
	}
	result := routercore.Plan{Target: target, Mode: mode, Warnings: []string{}, Problems: []string{}}
	if !routercore.ValidMode(mode) {
		result.Problems = append(result.Problems, "invalid_core_mode")
		return result
	}
	ctx = routerModeContext(ctx, mode)
	if !routercore.ValidCore(target) {
		result.Problems = append(result.Problems, "invalid_core")
		return result
	}
	if conf == nil || phase != "ready" {
		result.Problems = append(result.Problems, "core_starting")
		return result
	}
	result.Nodes = len(conf.Node)
	result.Groups = len(conf.Group)
	result.Installed = target == "dae" || target == "sing-box" && routerSingBoxInstalled() || target == "mihomo" && routerMihomoInstalled()
	result.Revision = routercore.Fingerprint([]any{current, currentMode, target, mode, conf, routerCurrentGeodataIdentity(m.dirs), result.Installed, routercore.SingBoxVersion, routercore.AdapterRevision, routerExtraIdentity(), routercore.MihomoVersion, routercore.CoreBinaryIdentity(routerSingBoxBinary), routercore.CoreBinaryIdentity(routerMihomoBinary)})
	var profile sbObject
	if target == "dae" {
		result.Problems = append(result.Problems, routerDaeNodeProblems(conf)...)
	}
	if target != "dae" {
		var warnings []string
		var err error
		ports := sbPorts{Mixed: 39001, API: 39002, DNS: 39003, Mode: mode, TProxy: 39006, Secret: "configuration-check-only"}
		profile, warnings, err = coreCanonicalConfig(conf, m.dirs, ports, !m.dry, target)
		if err == nil && target == "mihomo" {
			preserved := routerMihomoPreservesSniffedIP()
			profile, err = mihomoFromCanonical(profile, conf, ports, preserved)
			if !preserved && conf.Global.DialMode != "ip" && mihomoHasIPVersionPolicy(conf) {
				warnings = append(warnings, "旧版 mihomo 保留原地址转发；IPv6 域名代理修复需要在代理内核窗口检查并更新 NaiLink 兼容内核，现有节点与规则保留。")
			}
			for i := range warnings {
				warnings[i] = strings.ReplaceAll(warnings[i], "sing-box", "mihomo")
			}
			warnings = append(warnings, "mihomo 自动选择使用 URL 健康检查；DNS 策略由 NaiLink 私有转发器保留，不迁移原内核 DNS 缓存。")
		}
		result.Warnings = warnings
		if mode == "tproxy" {
			result.Warnings = append(result.Warnings, "非 TUN 接管保留管理地址与私有网段直连，DNS 53 端口交给 NaiLink 处理；Tor 子进程需使用 TUN。")
		}
		if err != nil {
			var nodes sbNodeProblems
			if errors.As(err, &nodes) {
				result.Problems = append(result.Problems, nodes...)
			} else {
				result.Problems = append(result.Problems, routercore.ProblemText(err.Error()))
			}
		}
		if !result.Installed {
			if target == "mihomo" {
				result.Problems = append(result.Problems, "mihomo_not_installed")
			} else {
				result.Problems = append(result.Problems, "singbox_not_installed")
			}
		}
	}
	if err := m.preflight(ctx, target); err != nil {
		switch err.Error() {
		case "tproxy_modules_unavailable", "core_tun_unavailable":
			result.Dependencies = append(result.Dependencies, err.Error())
		default:
			result.Problems = append(result.Problems, err.Error())
		}
	}
	if target != "dae" && !m.dry && len(result.Problems) == 0 && !routercore.ConntrackNetlinkAvailable() {
		result.Dependencies = append(result.Dependencies, "core_conntrack_unavailable")
	}
	if target != "dae" && mode == "tproxy" && !m.dry && len(result.Problems) == 0 && !slices.Contains(result.Dependencies, "tproxy_modules_unavailable") {
		if err := routerTProxyPreflight(ctx, conf); err != nil {
			if err.Error() == "tproxy_bridge_unsupported" {
				result.Dependencies = append(result.Dependencies, err.Error())
			} else {
				result.Problems = append(result.Problems, err.Error())
			}
		}
	}
	if len(result.Problems) == 0 && target != "dae" {
		if err := routerCheckNativeProfile(ctx, profile, target); err != nil {
			result.Problems = append(result.Problems, err.Error())
		}
	}
	result.Compatible = len(result.Problems) == 0 && len(result.Dependencies) == 0
	return result
}
func routerCurrentGeodataIdentity(dirs []string) []any {
	var result []any
	for _, dir := range append(append([]string{}, dirs...), "/usr/share/daed", "/usr/share/v2ray") {
		names := map[string]bool{"geoip.dat": true, "geosite.dat": true}
		if entries, err := os.ReadDir(dir); err == nil {
			for _, entry := range entries {
				if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".dat") {
					names[entry.Name()] = true
				}
			}
		}
		var ordered []string
		for name := range names {
			ordered = append(ordered, name)
		}
		sort.Strings(ordered)
		for _, name := range ordered {
			path := filepath.Join(dir, name)
			if st, err := os.Stat(path); err == nil {
				resolved, _ := filepath.EvalSymlinks(path)
				result = append(result, []any{resolved, st.Size(), st.ModTime().UnixNano()})
			}
		}
	}
	return result
}
func SwitchRouterCore(ctx context.Context, target, revision string, operation ...string) error {
	if !routercore.ValidCore(target) || !routercore.ValidRevision(revision) {
		return errors.New("invalid_core_request")
	}
	op := ""
	if len(operation) > 0 {
		op = operation[0]
	}
	if len(op) > 64 {
		return errors.New("invalid_core_request")
	}
	mode := ""
	if len(operation) > 1 {
		mode = operation[1]
		if !routercore.ValidMode(mode) {
			return errors.New("invalid_core_request")
		}
	}
	return queueRouterCore(ctx, &routerCoreSwitch{Target: target, Revision: revision, Operation: op, Mode: mode})
}

func ActivateRouterCoreUpdate(ctx context.Context, target, id string) error {
	if (target != "sing-box" && target != "mihomo") || !routercore.ValidCoreUpdateID(id) {
		return errors.New("invalid_core_request")
	}
	return queueRouterCore(ctx, &routerCoreSwitch{Target: target, Operation: id, Update: true})
}

func queueRouterCore(ctx context.Context, request *routerCoreSwitch) error {
	callback := make(chan error, 1)
	select {
	case ChReloadConfigs <- &ReloadMessage{Core: request, Callback: callback}:
	case <-ctx.Done():
		return ctx.Err()
	}
	// Cancellation never abandons a transaction half-way. A buffered callback
	// lets the manager finish rollback even if the requesting worker disappears.
	select {
	case err := <-callback:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (m *routerCoreManager) save(state routercore.State, phase string) error {
	if err := routercore.SaveState(m.root, state); err != nil {
		return errors.New("core_state_failed")
	}
	m.mu.Lock()
	m.state = state
	m.phase = phase
	m.mu.Unlock()
	return nil
}
func (m *routerCoreManager) start(ctx context.Context, name string, conf *daeConfig.Config) (routerCoreSession, error) {
	if name == "sing-box" || name == "mihomo" {
		binary := routerCoreBinary(name)
		if _, e := os.Lstat(binary); e == nil {
			lock, err := routercore.LockBinary(binary, false)
			if err != nil {
				return nil, errors.New("core_start_failed")
			}
			defer lock.Close()
		}
	}
	if ctx.Value(routerModeKey{}) == nil {
		m.mu.RLock()
		mode := m.state.Mode
		m.mu.RUnlock()
		ctx = routerModeContext(ctx, mode)
	}
	ctx, cancel := context.WithTimeout(ctx, routerCoreStartTimeout(conf))
	defer cancel()
	started := time.Now()
	session, err := m.factory(ctx, name, conf)
	if err != nil {
		return nil, err
	}
	prepared := time.Now()
	if err = routerSessionReady(ctx, session); err != nil {
		if m.log != nil {
			fields := logrus.Fields{"core": name, "prepare_ms": prepared.Sub(started).Milliseconds(), "verify_ms": time.Since(prepared).Milliseconds()}
			var failure *routerDaeRunError
			if errors.As(err, &failure) {
				fields["stage"], fields["reason"] = routerDaeStartupDiagnostic(failure)
			}
			m.log.WithFields(fields).Warn("Core startup readiness failed")
		}
		if stopErr := routerStopSession(session); stopErr != nil {
			return nil, errors.New("core_cleanup_failed")
		}
		return nil, err
	}
	return session, nil
}

// Readiness and cleanup share the same transaction boundary for all cores.
// A late Ready success must not commit a cancelled startup. Cleanup always has
// its own bounded budget, even when startup or state persistence has timed out.
func routerSessionReady(ctx context.Context, session routerCoreSession) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if session == nil {
		return errors.New("core_start_failed")
	}
	if err := session.Ready(ctx); err != nil {
		return err
	}
	return ctx.Err()
}

func routerStopSession(session routerCoreSession) error {
	if session == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return session.Stop(ctx)
}
func (m *routerCoreManager) switchTo(ctx context.Context, target, revision string, operation ...string) error {
	var modes []string
	if len(operation) > 1 && operation[1] != "" {
		modes = []string{operation[1]}
	}
	plan := m.plan(ctx, target, modes...)
	if !plan.Compatible {
		return errors.New("core_incompatible")
	}
	if plan.Revision != revision {
		return errors.New("core_configuration_changed")
	}
	return m.switchPrepared(ctx, target, operation...)
}
func (m *routerCoreManager) switchPrepared(ctx context.Context, target string, operation ...string) error {
	return m.switchWithUpdate(ctx, target, false, operation...)
}

func (m *routerCoreManager) switchWithUpdate(ctx context.Context, target string, update bool, operation ...string) error {
	m.mu.RLock()
	oldState, conf, old := m.state, m.conf, m.active
	m.mu.RUnlock()
	mode := routercore.CoreMode(oldState.Mode)
	if len(operation) > 1 && operation[1] != "" {
		mode = routercore.CoreMode(operation[1])
	}
	if !routercore.ValidMode(mode) {
		return errors.New("invalid_core_request")
	}
	if oldState.UpdatingBinary {
		return errors.New("core_rollback_failed")
	}
	if update && (oldState.Current != target || len(operation) == 0 || !routercore.ValidCoreUpdateID(operation[0])) {
		return errors.New("core_configuration_changed")
	}
	if !update && oldState.Current == target && routercore.CoreMode(oldState.Mode) == mode {
		return nil
	}
	if err := writeRouterCoreSnapshot(m.root, conf); err != nil {
		return errors.New("core_snapshot_failed")
	}
	var err error
	pending := routercore.State{Mode: oldState.Mode, PreviousMode: oldState.Mode, TargetMode: mode, Current: oldState.Current, Previous: oldState.Current, Target: target, Phase: "switching", Running: conf != EmptyConfig}
	if len(operation) > 0 {
		pending.Operation = operation[0]
	}
	var binary string
	var binaryLock *os.File
	if update {
		binary = routerCoreBinary(target)
		candidate := routercore.CoreUpdateCandidate(binary, pending.Operation)
		version, checkErr := routercore.ExpectedCoreVersion(candidate, target)
		if checkErr != nil || version == "" {
			return errors.New("core_update_version_invalid")
		}
		if _, checkErr = routercore.Read(routercore.ReceiptPath(candidate), 4096); checkErr != nil {
			return errors.New("core_update_version_invalid")
		}
		binaryLock, err = routercore.LockBinary(binary, true)
		if err != nil {
			return errors.New("busy")
		}
		if err = routercore.BackupCoreBinary(binary, pending.Operation); err != nil {
			binaryLock.Close()
			return errors.New("core_snapshot_failed")
		}
		pending.UpdatingBinary = true
	}
	if err = m.save(pending, "switching"); err != nil {
		if binaryLock != nil {
			binaryLock.Close()
		}
		return err
	}
	restoreBinary := func() error {
		if update && routercore.RestoreCoreBinary(binary, pending.Operation) != nil {
			pending.Phase, pending.Code = "rollback_failed", "core_rollback_failed"
			_ = m.save(pending, "failed")
			return errors.New("core_rollback_failed")
		}
		return nil
	}
	if update {
		err = activateStagedCore(binary, pending.Operation)
		binaryLock.Close()
		if err == nil && conf != EmptyConfig {
			err = routerCheckNative(routerModeContext(ctx, mode), conf, m.dirs, !m.dry, target)
		}
		if err != nil {
			if restoreErr := restoreBinary(); restoreErr != nil {
				return restoreErr
			}
			oldState.Operation, oldState.Phase, oldState.Code = pending.Operation, "rolled_back", "core_update_config_rejected"
			if err = m.save(oldState, "ready"); err != nil {
				return err
			}
			routercore.FinishCoreBackup(binary, pending.Operation, false)
			return errors.New("core_update_config_rejected")
		}
	}
	var videoNames *videoDNSNames
	if !m.dry && conf != nil && conf != EmptyConfig && mode == "tproxy" && oldState.Mode == "tproxy" {
		videoNames = snapshotVideoDNS(old)
	}
	if old != nil {
		stopCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err = old.Stop(stopCtx)
		cancel()
		if err != nil {
			if restoreErr := restoreBinary(); restoreErr != nil {
				return restoreErr
			}
			pending.Phase = "rollback_failed"
			pending.Code = "core_stop_failed"
			_ = m.save(pending, "failed")
			return errors.New("core_stop_failed")
		}
	}
	m.mu.Lock()
	m.active = nil
	m.mu.Unlock()
	candidate, err := m.start(routerModeContext(ctx, mode), target, conf)
	if err == nil {
		// The runtime must be ready before persisting the new selection.
		stable := routercore.State{Mode: mode, PreviousMode: oldState.Mode, Current: target, Previous: oldState.Current, Phase: "stable", Running: conf != EmptyConfig}
		if update {
			stable.Previous, stable.PreviousMode = oldState.Previous, oldState.PreviousMode
		}
		stable.Operation = pending.Operation
		err = routercore.SaveState(m.root, stable)
		if err == nil {
			m.mu.Lock()
			m.active = candidate
			m.state = stable
			m.phase = "ready"
			m.mu.Unlock()
			if update {
				routercore.FinishCoreBackup(binary, pending.Operation, true)
			}
			m.resumeVideoDNS(candidate, videoNames)
			m.log.WithField("core", target).Info("Core switch confirmed")
			return nil
		}
		stopErr := routerStopSession(candidate)
		if stopErr != nil {
			if restoreErr := restoreBinary(); restoreErr != nil {
				return restoreErr
			}
			pending.Phase = "rollback_failed"
			pending.Code = "core_cleanup_failed"
			_ = m.save(pending, "failed")
			return errors.New("core_cleanup_failed")
		}
	}
	if err != nil && err.Error() == "core_cleanup_failed" {
		if restoreErr := restoreBinary(); restoreErr != nil {
			return restoreErr
		}
		pending.Phase = "rollback_failed"
		pending.Code = "core_cleanup_failed"
		_ = m.save(pending, "failed")
		return err
	}
	if err != nil {
		code := err.Error()
		if regexp.MustCompile(`^[a-z_]{1,64}$`).MatchString(code) {
			m.log.WithFields(logrus.Fields{"target": target, "code": code}).Warn("Core candidate failed; restoring previous core")
		}
	}
	rollbackCtx, cancel := context.WithTimeout(context.Background(), routerCoreStartTimeout(conf))
	defer cancel()
	if restoreErr := restoreBinary(); restoreErr != nil {
		return restoreErr
	}
	restored, restoreErr := m.start(routerModeContext(rollbackCtx, oldState.Mode), oldState.Current, conf)
	pending.Current = oldState.Current
	pending.Phase = "rolled_back"
	pending.Code = "core_rolled_back"
	if restoreErr != nil {
		pending.Phase = "rollback_failed"
		pending.Code = "core_rollback_failed"
		_ = m.save(pending, "failed")
		return errors.New("core_rollback_failed")
	}
	pending.UpdatingBinary = false
	pending.Target, pending.TargetMode = "", ""
	if update {
		pending.Previous, pending.PreviousMode = oldState.Previous, oldState.PreviousMode
	}
	m.mu.Lock()
	m.active = restored
	m.mu.Unlock()
	if err = m.save(pending, "ready"); err != nil {
		return err
	}
	if update {
		routercore.FinishCoreBackup(binary, pending.Operation, false)
	}
	m.resumeVideoDNS(restored, videoNames)
	m.log.WithField("core", oldState.Current).Warn("Core switch failed; previous core restored")
	return errors.New("core_rolled_back")
}

func activateStagedCore(binary, operation string) error {
	candidate := routercore.CoreUpdateCandidate(binary, operation)
	data, err := routercore.Read(routercore.ReceiptPath(candidate), 4096)
	if err != nil {
		return err
	}
	if err = os.Rename(candidate, binary); err != nil {
		return err
	}
	return routercore.Write(routercore.ReceiptPath(binary), data)
}
func (m *routerCoreManager) startInitial(state routercore.State, conf *daeConfig.Config) (routerCoreSession, routercore.State, error) {
	ctx, cancel := context.WithTimeout(context.Background(), routerCoreStartTimeout(conf))
	initial, err := m.start(routerModeContext(ctx, state.Mode), state.Current, conf)
	cancel()
	// A verified startup after a previous exit supersedes its persisted
	// failure. API-only startup has not verified the forwarding path.
	if err == nil && state.Phase == "failed" && !m.dry && conf != nil && conf != EmptyConfig {
		restored := state
		restored.Phase, restored.Code, restored.Running = "stable", "core_restarted", true
		restored.Target, restored.TargetMode = "", ""
		if saveErr := m.save(restored, "starting"); saveErr != nil {
			if stopErr := routerStopSession(initial); stopErr != nil {
				return nil, state, errors.New("core_cleanup_failed")
			}
			return nil, state, saveErr
		}
		return initial, restored, nil
	}
	if err == nil || state.Current == "dae" || err.Error() == "core_cleanup_failed" {
		return initial, state, err
	}
	failed := state.Current
	candidates := []string{}
	if routercore.ValidCore(state.Previous) && (state.Previous != failed || routercore.CoreMode(state.Mode) != routercore.CoreMode(state.PreviousMode)) {
		candidates = append(candidates, state.Previous)
	}
	if state.Previous != "dae" {
		candidates = append(candidates, "dae")
	}
	for _, fallback := range candidates {
		ctx, cancel = context.WithTimeout(context.Background(), routerCoreStartTimeout(conf))
		initial, err = m.start(routerModeContext(ctx, state.PreviousMode), fallback, conf)
		cancel()
		if err != nil {
			if err.Error() == "core_cleanup_failed" {
				return nil, state, err
			}
			continue
		}
		state.Previous, state.Current, state.Target, state.Phase, state.Code = failed, fallback, "", "rolled_back", "core_startup_rolled_back"
		state.Mode, state.PreviousMode, state.TargetMode = state.PreviousMode, state.Mode, ""
		if saveErr := m.save(state, "ready"); saveErr != nil {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
			_ = initial.Stop(stopCtx)
			stopCancel()
			return nil, state, saveErr
		}
		return initial, state, nil
	}
	return nil, state, err
}

func Run(log *logrus.Logger, conf *daeConfig.Config, dirs []string, disableTimestamp, dry bool) (err error) {
	defer close(GracefullyExit)
	routerSetGeodataRoot(dirs)
	if err := routerRecoverGeodata(); err != nil {
		return err
	}
	routerCoreGlobal.RLock()
	root, recovered, lock := routerCoreGlobal.root, routerCoreGlobal.recovered, routerCoreGlobal.lock
	routerCoreGlobal.RUnlock()
	if lock != nil {
		defer lock.Close()
	}
	if root == "" {
		if len(dirs) == 0 {
			return errors.New("core_config_directory_missing")
		}
		root = dirs[0]
	}
	state, err := routercore.ReadState(root)
	if err != nil {
		return err
	}
	if recovered != nil {
		conf = recovered
		state.Current = state.Previous
		state.Mode = state.PreviousMode
	}
	recoveredBinary := state.UpdatingBinary
	recoveredTarget, recoveredOperation := state.Previous, state.Operation
	state.UpdatingBinary = false
	m := &routerCoreManager{root: root, log: log, dirs: dirs, dry: dry, conf: conf, state: state, phase: "starting"}
	m.preflight = func(ctx context.Context, target string) error {
		if dry {
			return nil
		}
		return routerCorePreflight(ctx, target)
	}
	m.factory = func(ctx context.Context, name string, c *daeConfig.Config) (routerCoreSession, error) {
		if name == "dae" {
			if problems := routerDaeNodeProblems(c); len(problems) > 0 {
				return nil, errors.New(strings.Join(problems, "；"))
			}
			return newRouterDaeSession(log, c, dirs, disableTimestamp, dry), nil
		}
		return newRouterNativeSession(ctx, log, c, dirs, !dry, name)
	}
	routerCoreGlobal.Lock()
	routerCoreGlobal.manager = m
	routerCoreGlobal.Unlock()
	initial, state, err := m.startInitial(state, conf)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.active = initial
	m.mu.Unlock()
	if recovered != nil {
		state.Target = ""
		state.TargetMode = ""
		state.Phase = "rolled_back"
		state.Code = "core_interrupted_recovered"
		if err = m.save(state, "ready"); err != nil {
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
			_ = initial.Stop(stopCtx)
			stopCancel()
			return err
		}
		if recoveredBinary {
			routercore.FinishCoreBackup(routerCoreBinary(recoveredTarget), recoveredOperation, false)
		}
	} else {
		m.mu.Lock()
		m.phase = "ready"
		m.mu.Unlock()
	}
	var restartWindow time.Time
	restarts := 0
	for {
		m.mu.RLock()
		active := m.active
		m.mu.RUnlock()
		var done <-chan error
		if active != nil {
			done = active.Done()
		}
		select {
		case message := <-ChReloadConfigs:
			if message == nil {
				if active != nil {
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					err = active.Stop(ctx)
					cancel()
				}
				return err
			}
			if message.Core != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 260*time.Second)
				if message.Core.Update {
					err = m.switchWithUpdate(ctx, message.Core.Target, true, message.Core.Operation)
				} else {
					err = m.switchTo(ctx, message.Core.Target, message.Core.Revision, message.Core.Operation, message.Core.Mode)
				}
				cancel()
				message.Callback <- err
				continue
			}
			if active == nil {
				message.Callback <- errors.New("core_not_running")
				continue
			}
			err = active.Reload(message)
			m.finishReload(active, message, err)
			message.Callback <- err
		case cause := <-done:
			m.logDaeExit(cause)
			// A dead core must not leave its network resources in place or silently
			// fall through to a different exit. Keep the API for diagnosis and recovery.
			cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			stopErr := active.Stop(cleanup)
			cancel()
			m.mu.Lock()
			m.active = nil
			m.phase = "failed"
			m.state.Code = "core_exited"
			m.mu.Unlock()
			if time.Since(restartWindow) > 5*time.Minute {
				restartWindow, restarts = time.Now(), 0
			}
			if stopErr == nil && restarts < 2 {
				restarts++
				if recoverErr := m.recoverExited(); recoverErr == nil {
					continue
				}
			}
			m.mu.RLock()
			failedState := m.state
			m.mu.RUnlock()
			failedState.Phase = "failed"
			if stopErr != nil {
				failedState.Code = "core_cleanup_failed"
			}
			_ = m.save(failedState, "failed")
			log.Error("Active core exited; automatic recovery exhausted or unsafe; management API remains available")
		}
	}
}

func (m *routerCoreManager) finishReload(active routerCoreSession, message *ReloadMessage, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active != active {
		return
	}
	if native, ok := active.(*routerSingBoxSession); ok {
		// Reload may replace the process on success or rollback. Do not retain
		// the stopped wrapper and its old DNS matchers, logs and traffic samples.
		m.active = native.current()
	}
	if err == nil && message.Geodata == nil {
		m.conf = message.Config
	}
}

func (m *routerCoreManager) recoverExited() error {
	m.mu.RLock()
	state, conf := m.state, m.conf
	m.mu.RUnlock()
	if err := writeRouterCoreSnapshot(m.root, conf); err != nil {
		return err
	}
	state.Previous, state.Target, state.Phase, state.Running = state.Current, state.Current, "switching", conf != EmptyConfig
	// This is a restart of the current core and mode, not a rollback to the
	// selection that preceded the last successful switch.
	state.PreviousMode, state.TargetMode = state.Mode, state.Mode
	if err := m.save(state, "recovering"); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), routerCoreStartTimeout(conf))
	defer cancel()
	session, err := m.start(ctx, state.Current, conf)
	if err != nil {
		state.Phase, state.Code = "rollback_failed", "core_recovery_failed"
		_ = m.save(state, "failed")
		return err
	}
	state.Target, state.TargetMode, state.Phase, state.Code = "", "", "stable", "core_restarted"
	if err = m.save(state, "ready"); err != nil {
		if cleanupErr := routerStopSession(session); cleanupErr != nil {
			return errors.New("core_cleanup_failed")
		}
		return err
	}
	m.mu.Lock()
	m.active = session
	m.mu.Unlock()
	m.log.WithField("core", state.Current).Warn("Exited core restarted and connectivity verified")
	return nil
}

func (m *routerCoreManager) logDaeExit(cause error) {
	var failure *routerDaeRunError
	if m.log == nil || !errors.As(cause, &failure) {
		return
	}
	stage, reason := routerDaeStartupDiagnostic(failure)
	m.log.WithFields(logrus.Fields{"core": "dae", "stage": stage, "reason": reason}).Warn("Active core exited")
}

// Keep the original error available to internal callers without exposing node,
// subscription, path or verifier text in API errors or normal startup logs.
type routerDaeRunError struct {
	stage string
	err   error
}

func (e *routerDaeRunError) Error() string { return "core_start_failed" }
func (e *routerDaeRunError) Unwrap() error { return e.err }

func (s *routerDaeSession) startupFailure() error {
	return &routerDaeRunError{stage: "daemon", err: s.exitErr}
}

func routerDaeStartupDiagnostic(failure *routerDaeRunError) (stage, reason string) {
	stage, reason = "daemon", "startup_failed"
	if failure.err == nil {
		return stage, "unexpected_exit"
	}
	// All emitted fields are literals. The original message can contain private
	// configuration, so never log it or use it directly as a diagnostic field.
	for err := error(failure); err != nil; err = errors.Unwrap(err) {
		if tagged, ok := err.(*routerDaeRunError); ok {
			switch tagged.stage {
			case "namespace", "listen", "node_dns":
				stage = tagged.stage
			}
		}
		for _, known := range []struct{ prefix, stage string }{
			{"failed to setup dae netns:", "namespace_setup"},
			{"load eBPF objects:", "ebpf_load"},
			{"validate bpf maps:", "ebpf_maps"},
			{"failed to get kernel version:", "kernel_version"},
			{"rlimit.RemoveMemlock:", "memory_lock"},
			{"failed to create group ", "group"},
			{"ApplyRulesOptimizers error:", "routing"},
			{"NewRoutingMatcherBuilder:", "routing"},
			{"routing kernspace snapshot:", "routing"},
			{"RoutingMatcherBuilder.BuildUserspace:", "routing"},
			{"daeConfig.subscription is not supported", "configuration"},
		} {
			if strings.HasPrefix(err.Error(), known.prefix) {
				stage = known.stage
				break
			}
		}
	}
	if stage == "daemon" {
		var pathError *os.PathError
		if errors.As(failure, &pathError) {
			stage = "filesystem"
		}
	}
	for _, known := range []struct {
		err    error
		reason string
	}{
		{context.Canceled, "canceled"}, {context.DeadlineExceeded, "timeout"},
		{syscall.EPERM, "permission_denied"}, {syscall.EACCES, "permission_denied"},
		{syscall.ENOENT, "not_found"}, {syscall.ENODEV, "device_unavailable"},
		{syscall.EAFNOSUPPORT, "protocol_unsupported"}, {syscall.EPROTONOSUPPORT, "protocol_unsupported"},
		{syscall.EOPNOTSUPP, "operation_unsupported"}, {syscall.ENOSYS, "operation_unsupported"},
		{syscall.EADDRINUSE, "address_in_use"}, {syscall.ENOMEM, "out_of_memory"},
		{syscall.ENOSPC, "resource_exhausted"}, {syscall.EINVAL, "invalid_argument"},
		{syscall.EROFS, "read_only_filesystem"}, {syscall.EBUSY, "resource_busy"},
		{syscall.EEXIST, "already_exists"}, {syscall.ETIMEDOUT, "timeout"},
	} {
		if errors.Is(failure, known.err) {
			reason = known.reason
			break
		}
	}
	return stage, reason
}

type routerDaeSession struct {
	nodeDNS *mhDNSBridge
	dnsMu   sync.Mutex
	reload  chan *ReloadMessage
	done    chan error
	exit    chan struct{}
	exitErr error // Written before exit closes; read only after observing that close.
	dry     bool
	conf    *daeConfig.Config
}

func newRouterDaeSession(log *logrus.Logger, conf *daeConfig.Config, dirs []string, noTimestamp, dry bool) *routerDaeSession {
	if conf != EmptyConfig {
		conf = deepcopy.Copy(conf).(*daeConfig.Config)
	}
	s := &routerDaeSession{reload: make(chan *ReloadMessage), done: make(chan error, 1), exit: make(chan struct{}), dry: dry, conf: conf}
	effective, bridge, dnsErr := routerWithNodeDNS(conf, log)
	s.conf = effective
	s.nodeDNS = bridge
	go func() {
		err := dnsErr
		if err != nil {
			err = &routerDaeRunError{stage: "node_dns", err: err}
		}
		if err == nil {
			err = routerRunDAE(log, effective, dirs, noTimestamp, dry, s.reload)
		}
		s.dnsMu.Lock()
		if s.nodeDNS != nil {
			s.nodeDNS.Close()
		}
		s.dnsMu.Unlock()
		s.exitErr = err
		s.done <- err
		close(s.exit)
	}()
	return s
}
func (s *routerDaeSession) Done() <-chan error { return s.done }
func (s *routerDaeSession) Ready(ctx context.Context) error {
	if s.dry {
		cb := make(chan error, 1)
		select {
		case s.reload <- &ReloadMessage{Config: s.conf, Callback: cb}:
		case <-s.exit:
			return s.startupFailure()
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case err := <-cb:
			return err
		case <-s.exit:
			return s.startupFailure()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	timer := time.NewTicker(50 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-s.exit:
			return s.startupFailure()
		default:
		}
		if status := readRouterDaeReadiness(false); status.Ready && (s.conf == EmptyConfig || status.Configured) {
			return nil
		}
		select {
		case <-s.exit:
			return s.startupFailure()
		case <-timer.C:
		case <-ctx.Done():
			return errors.New("core_not_ready")
		}
	}
}
func (s *routerDaeSession) Reload(msg *ReloadMessage) error {
	if msg.Config != nil {
		if problems := routerDaeNodeProblems(msg.Config); len(problems) > 0 {
			return errors.New(strings.Join(problems, "；"))
		}
	}
	cb := make(chan error, 1)
	copy := *msg
	copy.Callback = cb
	if copy.Config != nil && copy.Config != EmptyConfig && copy.Geodata == nil {
		copy.Config = deepcopy.Copy(copy.Config).(*daeConfig.Config)
	}
	var bridge *mhDNSBridge
	if copy.Config != nil && copy.Geodata == nil {
		var err error
		copy.Config, bridge, err = routerWithNodeDNS(copy.Config, nil)
		if err != nil {
			return err
		}
	}
	defer func() {
		if bridge != nil {
			bridge.Close()
		}
	}()
	select {
	case s.reload <- &copy:
	case <-s.exit:
		return errors.New("core_exited")
	}
	select {
	case err := <-cb:
		if err == nil && copy.Config != nil && copy.Geodata == nil {
			s.dnsMu.Lock()
			if s.nodeDNS != nil {
				s.nodeDNS.Close()
			}
			s.nodeDNS = bridge
			bridge = nil
			s.dnsMu.Unlock()
		}
		return err
	case <-s.exit:
		return errors.New("core_exited")
	}
}
func (s *routerDaeSession) Stop(ctx context.Context) error {
	select {
	case <-s.exit:
		return nil
	default:
	}
	select {
	case s.reload <- nil:
	case <-s.exit:
		return nil
	case <-ctx.Done():
		return errors.New("core_stop_failed")
	}
	select {
	case <-s.exit:
		return nil
	case <-ctx.Done():
		return errors.New("core_stop_failed")
	}
}

func routerExtraIdentity() string {
	directory, err := routercore.ExtraDirectory(routerExtraRoot)
	if err != nil {
		return "missing"
	}
	return directory
}
