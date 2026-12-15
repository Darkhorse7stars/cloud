package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"hanzo.ai/cloud/sdk/coord"
)

// The cluster over the deployment's coord. A node's socket lands on one pod and its
// invocations land on any, so a pod that does not hold the node asks the live pods
// which one does, and sends the invocation to that pod. Both travel on the coord's
// bus, sealed under the deployment's master: only a pod of this deployment can ask
// or answer, so there is no peer address to resolve and no peer token to mint, and
// the pods asked are the live set by construction, not a claim that outlives its
// pod.
//
// A pod answers only from its own socket table, and an invocation it is sent runs
// strictly locally (invokeLocal), so a forward cannot chain into another forward.

const (
	busHeld   = "node.held"
	busInvoke = "node.invoke"
)

// BusCluster is the wiring of a registry that spans the pods of c's deployment. Pass
// it to WithCluster, and call Serve on the registry it builds.
func BusCluster(c *coord.Coord) Cluster {
	return Cluster{Replica: c.Owner(), Presence: busPresence{c}, Hop: busHop{c}}
}

// Serve answers the other pods about this registry's sockets. It answers the
// function that stops answering.
func (r *Registry) Serve(c *coord.Coord) func() {
	stopHeld := c.Serve(busHeld, func(_ context.Context, _ string, body []byte) ([]byte, bool) {
		var key NodeKey
		if json.Unmarshal(body, &key) != nil {
			return nil, false
		}
		r.mu.RLock()
		_, held := r.byKey[key]
		r.mu.RUnlock()
		return nil, held
	})
	stopInvoke := c.Serve(busInvoke, func(ctx context.Context, _ string, body []byte) ([]byte, bool) {
		var in peerInvoke
		if json.Unmarshal(body, &in) != nil || in.Org == "" || in.NodeID == "" {
			return nil, false
		}
		out, err := json.Marshal(r.answerPeer(ctx, in))
		return out, err == nil
	})
	return func() { stopHeld(); stopInvoke() }
}

// busPresence finds the pod that holds a node by asking the live pods. Nothing is
// claimed, renewed or released: what a pod holds is its socket table.
type busPresence struct{ c *coord.Coord }

func (busPresence) Claim(context.Context, NodeKey, string, time.Duration) error { return nil }
func (busPresence) Renew(context.Context, NodeKey, string, time.Duration) error { return nil }
func (busPresence) Release(context.Context, NodeKey, string) error              { return nil }

func (p busPresence) Lookup(ctx context.Context, key NodeKey) (string, error) {
	body, err := json.Marshal(key)
	if err != nil {
		return "", err
	}
	a, ok, err := p.c.Call(ctx, busHeld, body)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ErrNoSuchNode
	}
	return a.From, nil
}

// busHop sends an invocation to the pod Lookup named.
type busHop struct{ c *coord.Coord }

func (h busHop) Forward(ctx context.Context, pod string, key NodeKey, req []byte, timeout time.Duration) (InvokeResult, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	body, err := json.Marshal(peerInvoke{Org: key.Org, NodeID: key.NodeID, Frame: req, TimeoutMS: timeout.Milliseconds()})
	if err != nil {
		return InvokeResult{}, err
	}
	// The owner's own timeout fires first, so an unanswering node comes back as a
	// clean ErrInvokeTimeout rather than a question nobody answered.
	ctx, cancel := context.WithTimeout(ctx, timeout+peerHopMargin)
	defer cancel()
	a, ok, err := h.c.CallPod(ctx, pod, busInvoke, body)
	if err != nil {
		return InvokeResult{}, fmt.Errorf("bot: forward %s to pod %s: %w", key, pod, err)
	}
	if !ok {
		return InvokeResult{}, ErrNoSuchNode
	}
	var ans peerAnswer
	if err := json.Unmarshal(a.Body, &ans); err != nil {
		return InvokeResult{}, fmt.Errorf("bot: forward %s to pod %s: %w", key, pod, err)
	}
	return ans.result(pod, key)
}

// result is the hop's outcome: the closed set of answers that survive a hop, with
// the sentinels re-raised on this side.
func (a peerAnswer) result(pod string, key NodeKey) (InvokeResult, error) {
	switch a.Err {
	case "":
		return InvokeResult{OK: a.OK, Payload: a.Payload, Code: a.Code, Message: a.Message}, nil
	case peerErrNoSuchNode:
		return InvokeResult{}, ErrNoSuchNode
	case peerErrTimeout:
		return InvokeResult{}, ErrInvokeTimeout
	case peerErrNodeGone:
		return InvokeResult{}, ErrNodeGone
	case peerErrDenied:
		// A refusal reads the same wherever the socket is.
		return InvokeResult{}, &Denied{Code: a.Code, Message: a.Message}
	default:
		return InvokeResult{}, errors.New("bot: pod " + pod + " refused " + key.String() + ": " + a.Message)
	}
}
