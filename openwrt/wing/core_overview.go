// SPDX-License-Identifier: AGPL-3.0-only
package dae

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/daeuniverse/dae-wing/routercore"
)

type routerConnectionTotals struct {
	Upload, Download uint64
	Connections, UDP int
}

type routerTrafficFrame struct {
	Up        *uint64 `json:"up"`
	Down      *uint64 `json:"down"`
	UpTotal   *uint64 `json:"upTotal"`
	DownTotal *uint64 `json:"downTotal"`
}

// The caller holds statsMu while using the feed. One stream is shared by all
// dashboard tabs and only stays open while statistics are being requested.
type routerTrafficFeed struct {
	frame                    routerTrafficFrame
	at, wantedUntil, retryAt time.Time
	running                  bool
}

func (s *routerSingBoxSession) wantTraffic(now time.Time) {
	s.traffic.wantedUntil = now.Add(8 * time.Second)
	if !s.traffic.running && !now.Before(s.traffic.retryAt) {
		s.traffic.running = true
		go s.readTraffic()
	}
}

func (s *routerSingBoxSession) readTraffic() {
	idle := false
	defer func() {
		s.statsMu.Lock()
		s.traffic.running = false
		if !idle {
			s.traffic.retryAt = time.Now().Add(15 * time.Second)
			// Revert promptly to connection-based sampling if the stream fails.
			if !s.traffic.at.IsZero() && s.statsError == nil {
				s.statsNextAt = time.Now()
			}
		}
		s.statsMu.Unlock()
	}()
	client, lifetime, err := s.controlAPIClient()
	if err != nil {
		return
	}
	streamClient := *client
	streamClient.Timeout = 0
	ctx, cancel := context.WithCancel(lifetime)
	defer cancel()
	watchdog := time.AfterFunc(4*time.Second, cancel)
	defer watchdog.Stop()
	request, err := http.NewRequestWithContext(ctx, "GET", "http://"+routercore.SocksAddress(s.ports.API)+"/traffic", nil)
	if err != nil {
		return
	}
	request.Header.Set("Authorization", "Bearer "+s.ports.Secret)
	response, err := streamClient.Do(request)
	if err != nil {
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return
	}
	reader := bufio.NewScanner(response.Body)
	reader.Buffer(make([]byte, 512), 4096)
	for reader.Scan() {
		var frame routerTrafficFrame
		if json.Unmarshal(reader.Bytes(), &frame) != nil || frame.Up == nil || frame.Down == nil {
			return
		}
		watchdog.Reset(4 * time.Second)
		now := time.Now()
		s.statsMu.Lock()
		idle = !now.Before(s.traffic.wantedUntil)
		if !idle {
			s.traffic.frame, s.traffic.at = frame, now
		}
		s.statsMu.Unlock()
		if idle {
			return
		}
	}
}

func routerJSONEnd(decoder *json.Decoder) error {
	_, err := decoder.Token()
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("multiple control JSON values")
}

// Unknown fields may contain nested future metadata. Skip them without keeping
// their contents, with a nesting bound in addition to the HTTP byte/time limits.
func routerSkipJSON(decoder *json.Decoder, depth int) error {
	if depth > 64 {
		return errors.New("control JSON nesting limit")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if delimiter, ok := token.(json.Delim); ok {
		if delimiter != '{' && delimiter != '[' {
			return errors.New("unexpected control JSON delimiter")
		}
		for decoder.More() {
			if delimiter == '{' {
				if _, err = decoder.Token(); err != nil {
					return err
				}
			}
			if err = routerSkipJSON(decoder, depth+1); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
	}
	return err
}

func routerReadConnectionTotals(reader io.Reader) (routerConnectionTotals, error) {
	var result routerConnectionTotals
	decoder := json.NewDecoder(reader)
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return result, errors.New("expected connection snapshot object")
	}
	seen := make(map[string]bool, 3)
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return result, err
		}
		key, ok := token.(string)
		if !ok {
			return result, errors.New("invalid snapshot key")
		}
		switch key {
		case "uploadTotal", "downloadTotal", "connections":
			if seen[key] {
				return result, errors.New("duplicate snapshot field")
			}
			seen[key] = true
		}
		switch key {
		case "uploadTotal":
			err = decoder.Decode(&result.Upload)
		case "downloadTotal":
			err = decoder.Decode(&result.Download)
		case "connections":
			token, err = decoder.Token()
			if err != nil {
				return result, err
			}
			if token == nil { // Both cores can return null when no connections exist.
				continue
			}
			if token != json.Delim('[') {
				return result, errors.New("invalid connection list")
			}
			for decoder.More() {
				var connection struct {
					Metadata struct{ Network string } `json:"metadata"`
				}
				if err = decoder.Decode(&connection); err != nil {
					return result, err
				}
				result.Connections++
				if connection.Metadata.Network == "udp" {
					result.UDP++
				}
			}
			_, err = decoder.Token()
		default:
			err = routerSkipJSON(decoder, 0)
		}
		if err != nil {
			return result, err
		}
	}
	if _, err = decoder.Token(); err != nil {
		return result, err
	}
	if len(seen) != 3 {
		return result, errors.New("incomplete connection snapshot")
	}
	return result, routerJSONEnd(decoder)
}

func ReadRouterReadiness(details bool) RouterReadiness {
	m := currentRouterCoreManager()
	if m != nil {
		m.mu.RLock()
		name, phase, conf, active := m.state.Current, m.phase, m.conf, m.active
		m.mu.RUnlock()
		if phase != "ready" {
			return RouterReadiness{Core: name, Phase: "core_" + phase}
		}
		if name != "dae" {
			result := RouterReadiness{Core: name, Phase: "starting", Configured: conf != EmptyConfig}
			if s, ok := active.(*routerSingBoxSession); ok {
				s = s.current()
				result.Listening = s.ready.Load()
				result.Ready = result.Listening
				result.Initialized = result.Listening
				result.DNSReady = result.Listening
				result.RoutingReady = result.Listening
				result.RestartDNS = "core_specific_cache"
				if result.Ready {
					result.Phase = "ready"
					if !result.Configured {
						result.Phase = "inactive"
					}
				}
			}
			return result
		}
	}
	result := readRouterDaeReadiness(details)
	result.Core = "dae"
	return result
}
func routerCoreOverview(windowSec, maxPoints int) (*RuntimeOverview, bool, error) {
	m := currentRouterCoreManager()
	if m == nil {
		return nil, false, nil
	}
	m.mu.RLock()
	name, active := m.state.Current, m.active
	m.mu.RUnlock()
	if name == "dae" {
		return nil, false, nil
	}
	original, ok := active.(*routerSingBoxSession)
	if !ok {
		return nil, true, errors.New("core_not_ready")
	}
	s := original.current()
	s.statsMu.Lock()
	defer s.statsMu.Unlock()
	now := time.Now()
	s.wantTraffic(now)
	if !now.Before(s.statsNextAt) {
		var connections routerConnectionTotals
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := s.readAPI(ctx, "/connections", 16<<20, func(reader io.Reader) error {
			var err error
			connections, err = routerReadConnectionTotals(reader)
			return err
		})
		cancel()
		now = time.Now()
		s.statsError = err
		if err != nil {
			s.statsNextAt = now.Add(5 * time.Second)
			if !s.traffic.at.IsZero() && now.Sub(s.traffic.at) < 4*time.Second {
				s.statsNextAt = now.Add(15 * time.Second)
			}
			if s.log != nil && (s.statsLogAt.IsZero() || now.Sub(s.statsLogAt) >= 30*time.Second) {
				s.statsLogAt = now
				s.log.WithField("core", name).WithField("code", err.Error()).Warn("Core runtime statistics unavailable; proxy configuration unchanged")
			}
		} else {
			interval := time.Second
			if connections.Connections >= 8192 {
				interval = 4 * time.Second
			} else if connections.Connections >= 2048 {
				interval = 2 * time.Second
			}
			if !s.traffic.at.IsZero() && now.Sub(s.traffic.at) < 4*time.Second {
				interval *= 10
			}
			s.statsNextAt = now.Add(interval)
			next := &RuntimeOverview{UpdatedAt: now, ConnectionsAt: now, TotalsAt: now, UploadTotal: connections.Upload, DownloadTotal: connections.Download, ActiveConnections: connections.Connections, UDPSessions: connections.UDP}
			if previous := s.stats; previous != nil {
				seconds := now.Sub(previous.UpdatedAt).Seconds()
				if next.UploadTotal >= previous.UploadTotal {
					next.UploadRate = uint64(float64(next.UploadTotal-previous.UploadTotal) / seconds)
				}
				if next.DownloadTotal >= previous.DownloadTotal {
					next.DownloadRate = uint64(float64(next.DownloadTotal-previous.DownloadTotal) / seconds)
				}
			}
			s.stats = next
		}
	}
	result := RuntimeOverview{}
	if s.stats != nil {
		result = *s.stats
	}
	if !s.traffic.at.IsZero() && (now.Sub(s.traffic.at) < 4*time.Second || s.traffic.at.After(result.UpdatedAt)) {
		rates := s.traffic.frame
		result.UploadRate, result.DownloadRate = *rates.Up, *rates.Down
		if s.traffic.at.After(result.UpdatedAt) {
			result.UpdatedAt = s.traffic.at
		}
	}
	// sing-box supplies rates only. Keep its last measured totals with
	// their timestamp instead of estimating them from sampled rates.
	if rates := s.traffic.frame; rates.UpTotal != nil && rates.DownTotal != nil && s.traffic.at.After(result.TotalsAt) {
		result.UploadTotal, result.DownloadTotal = *rates.UpTotal, *rates.DownTotal
		result.TotalsAt = s.traffic.at
	}
	if result.UpdatedAt.IsZero() {
		return nil, true, s.statsError
	}
	if len(s.samples) == 0 || result.UpdatedAt.After(s.samples[len(s.samples)-1].Timestamp) {
		s.samples = append(s.samples, RuntimeTrafficSample{Timestamp: result.UpdatedAt, UploadRate: result.UploadRate, DownloadRate: result.DownloadRate})
		first := 0
		for first < len(s.samples) && (now.Sub(s.samples[first].Timestamp) > time.Hour || len(s.samples)-first > 7200) {
			first++
		}
		if first > 0 {
			s.samples = append([]RuntimeTrafficSample(nil), s.samples[first:]...)
		}
	}
	if windowSec < 1 {
		windowSec = 60
	}
	if windowSec > 3600 {
		windowSec = 3600
	}
	if maxPoints < 2 {
		maxPoints = 60
	}
	if maxPoints > 600 {
		maxPoints = 600
	}
	var available []RuntimeTrafficSample
	for _, sample := range s.samples {
		if now.Sub(sample.Timestamp) <= time.Duration(windowSec)*time.Second {
			available = append(available, sample)
		}
	}
	if len(available) <= maxPoints {
		result.Samples = available
	} else {
		for i := 0; i < maxPoints; i++ {
			result.Samples = append(result.Samples, available[i*(len(available)-1)/(maxPoints-1)])
		}
	}
	return &result, true, nil
}
