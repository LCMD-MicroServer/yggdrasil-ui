package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	// A new peer list is only committed once at least one candidate actually
	// comes up. Behind a transparent proxy the TCP handshake says nothing about
	// whether a node really speaks yggdrasil, so the measurement cannot decide.
	peerVerifyTimeout  = 20 * time.Second
	peerVerifyInterval = 2 * time.Second
	// Hard cap so incremental merging cannot grow the config forever.
	peerListLimit = 12
	// A TCP handshake this fast to a remote peer is physically impossible: some
	// local proxy answered the connect instead of the real host.
	peerImplausibleLatencyMS = 3.0
)

// mergePeers keeps the existing peers first (they are known to work), then adds
// new candidates, de-duplicating and capping the result.
func mergePeers(existing, candidates []string, limit int) []string {
	seen := make(map[string]bool, len(existing)+len(candidates))
	out := make([]string, 0, len(existing)+len(candidates))
	appendList := func(list []string) {
		for _, peer := range list {
			peer = strings.TrimSpace(peer)
			if peer == "" || seen[peer] {
				continue
			}
			seen[peer] = true
			out = append(out, peer)
		}
	}
	appendList(existing)
	appendList(candidates)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// keepUpPeers filters a list down to the peers the router reports as up,
// preserving the original order.
func keepUpPeers(peers []string, up map[string]bool) []string {
	out := make([]string, 0, len(peers))
	for _, peer := range peers {
		if up[peer] {
			out = append(out, peer)
		}
	}
	return out
}

// routerPeersUp asks the router which peers are currently up.
func (a *App) routerPeersUp(ctx context.Context) (map[string]bool, error) {
	if a.adminEndpoint == "" {
		return nil, errors.New("Yggdrasil admin endpoint is not configured")
	}
	raw, err := runYggdrasilJSON(ctx, a.adminEndpoint, "getPeers")
	if err != nil {
		return nil, err
	}
	var env struct {
		Peers []yggPeer `json:"peers"`
	}
	if err := unmarshalYggJSON(raw, &env); err != nil {
		return nil, err
	}
	up := make(map[string]bool, len(env.Peers))
	for _, peer := range env.Peers {
		if peer.Up {
			up[peer.URI] = true
		}
	}
	return up, nil
}

// waitForAnyUp polls until at least one of the candidates is up.
func (a *App) waitForAnyUp(ctx context.Context, candidates []string, timeout time.Duration) (map[string]bool, error) {
	wanted := make(map[string]bool, len(candidates))
	for _, peer := range candidates {
		wanted[peer] = true
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		up, err := a.routerPeersUp(ctx)
		if err == nil {
			found := make(map[string]bool, len(candidates))
			for uri := range up {
				if wanted[uri] {
					found[uri] = true
				}
			}
			if len(found) > 0 {
				return found, nil
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, fmt.Errorf("no peer came up within %s", timeout)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(peerVerifyInterval):
		}
	}
}

// switchPeers applies a candidate peer list without ever being able to leave the
// node with no working peers:
//
//  1. merge the candidates with the current peers, so a working peer is not
//     dropped before a replacement is proven;
//  2. write the config and hot-reload;
//  3. wait until at least one *candidate* is up;
//  4. roll back to the previous list when none is, otherwise keep only the
//     peers that are actually up.
func (a *App) switchPeers(ctx context.Context, oldPeers, candidates []string) ([]string, error) {
	if len(candidates) == 0 {
		return oldPeers, errors.New("没有候选 Peer")
	}

	merged := mergePeers(oldPeers, candidates, peerListLimit)
	if err := writePeers(a.configFile, merged); err != nil {
		return oldPeers, fmt.Errorf("写入 Peer 配置失败：%w", err)
	}
	_ = a.hotReloadPeers(oldPeers, merged)

	up, waitErr := a.waitForAnyUp(ctx, candidates, peerVerifyTimeout)
	if len(up) == 0 {
		detail := "候选 Peer 全部未建立连接"
		if waitErr != nil {
			detail = waitErr.Error()
		}
		// Put the previous list back: it is the only thing known to have worked.
		var rollbackErr error
		if len(oldPeers) > 0 {
			if err := writePeers(a.configFile, oldPeers); err != nil {
				rollbackErr = err
			} else if err := a.hotReloadPeers(merged, oldPeers); err != nil {
				rollbackErr = err
			}
		}
		if rollbackErr != nil {
			return oldPeers, fmt.Errorf("%s；回滚失败：%w", detail, rollbackErr)
		}
		return oldPeers, fmt.Errorf("%s（%s 内），已回滚到原有 %d 个 Peer", detail, peerVerifyTimeout, len(oldPeers))
	}

	// Drop peers that did not come up so dead entries do not accumulate.
	allUp, err := a.routerPeersUp(ctx)
	if err != nil {
		allUp = up
	}
	applied := keepUpPeers(merged, allUp)
	if len(applied) == 0 {
		applied = mergePeers(nil, candidates, peerListLimit)
	}
	if len(applied) != len(merged) {
		if err := writePeers(a.configFile, applied); err == nil {
			_ = a.hotReloadPeers(merged, applied)
		}
	}
	return applied, nil
}

// minMeasuredLatency reports the best latency among reachable candidates.
func minMeasuredLatency(peers []PublicPeer) float64 {
	best := math.Inf(1)
	for _, peer := range peers {
		if peer.LatencyError == "" && peer.LatencyMS > 0 && peer.LatencyMS < best {
			best = peer.LatencyMS
		}
	}
	return best
}
