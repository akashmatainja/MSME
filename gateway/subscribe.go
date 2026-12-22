package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

// Subscription mode ("opcua.mode": "subscribe").
//
// Instead of reading every node on a timer, the gateway creates one OPC UA
// subscription with a monitored item per node, and the server reports only
// values that changed (or moved by more than the deadband). Two streams go to
// the backend:
//
//   - live:  changed values, coalesced and sent about once a second with
//     "live": true. The backend broadcasts them but does not store them, and
//     they are never buffered: if the backend is unreachable they are dropped.
//   - store: every poll interval (set on the Gateways page) the latest value of
//     every node is sent with the current time, buffered like poll mode. This
//     keeps storage at the same rate as poll mode and keeps values that don't
//     change fresh on the dashboard.

const (
	monitorChunk     = 500 // monitored items per CreateMonitoredItems request
	liveSendInterval = time.Second
	firstValueGrace  = 10 * time.Second // after subscribing, missing initial values are not reported yet
)

// serverCurrentTime is ns=0;i=2258 (Server_ServerStatus_CurrentTime), read as a cheap session check.
var serverCurrentTime = ua.NewNumericNodeID(0, 2258)

type subValue struct {
	reading Reading // last good value (Ts = source or receive time)
	good    bool
	err     string
}

type Subscriber struct {
	r            *Reader
	sampling     time.Duration
	deadbandType ua.DeadbandType
	deadband     float64

	client    *opcua.Client // client the subscription belongs to
	sub       *opcua.Subscription
	stop      context.CancelFunc // stops the notification consumer
	sig       string             // config signature the subscription was built for
	nodes     []pendingNode      // index = monitored item client handle
	invalid   []NodeProblem      // node IDs that do not parse
	createdAt time.Time

	mu     sync.Mutex
	latest map[uint32]*subValue
	dirty  map[uint32]Reading
	broken error // set by the consumer when the subscription reports an error
}

func newSubscriber(r *Reader, cfg OPCUAConfig) *Subscriber {
	s := &Subscriber{
		r:        r,
		sampling: time.Duration(cfg.SamplingIntervalMs) * time.Millisecond,
		deadband: cfg.DeadbandValue,
		latest:   map[uint32]*subValue{},
		dirty:    map[uint32]Reading{},
	}
	switch strings.ToLower(cfg.DeadbandType) {
	case "absolute":
		s.deadbandType = ua.DeadbandTypeAbsolute
	case "percent":
		s.deadbandType = ua.DeadbandTypePercent
	}
	return s
}

func configSignature(machines []RemoteMachine) string {
	parts := make([]string, 0)
	for _, m := range machines {
		for _, n := range m.Nodes {
			parts = append(parts, m.MachineID+"|"+n.MetricKey+"|"+n.NodeID+"|"+n.Unit)
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, "\n")
}

// Tick keeps the subscription in line with the config and the connection, and
// returns the latest value of every node (Ts = now) for storage. Its results
// mirror Reader.ReadAll, including Reader.LastProblems.
func (s *Subscriber) Tick(ctx context.Context, machines []RemoteMachine) (readings []Reading, ok, bad int, err error) {
	if err := s.sync(ctx, machines); err != nil {
		return nil, 0, 0, err
	}

	now := time.Now().UTC()
	waitingOK := time.Since(s.createdAt) < firstValueGrace
	problems := append([]NodeProblem(nil), s.invalid...)
	bad = len(s.invalid)

	s.mu.Lock()
	for h, p := range s.nodes {
		v := s.latest[uint32(h)]
		switch {
		case v == nil:
			if waitingOK {
				continue
			}
			bad++
			problems = append(problems, NodeProblem{p.machine.MachineCode, p.node.MetricKey, p.node.NodeID, "no value received from the subscription"})
		case !v.good:
			bad++
			problems = append(problems, NodeProblem{p.machine.MachineCode, p.node.MetricKey, p.node.NodeID, v.err})
		default:
			ok++
			rd := v.reading
			rd.Ts = now
			readings = append(readings, rd)
		}
	}
	s.mu.Unlock()

	s.r.LastProblems = problems
	return readings, ok, bad, nil
}

// TakeLive returns the values that changed since the last call.
func (s *Subscriber) TakeLive() []Reading {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.dirty) == 0 {
		return nil
	}
	out := make([]Reading, 0, len(s.dirty))
	for _, r := range s.dirty {
		r.Live = true
		out = append(out, r)
	}
	s.dirty = map[uint32]Reading{}
	return out
}

// Stop deletes the subscription (used when no node is configured any more).
func (s *Subscriber) Stop() {
	s.teardown(true)
	s.sig = ""
}

func (s *Subscriber) sync(ctx context.Context, machines []RemoteMachine) error {
	s.mu.Lock()
	broken := s.broken
	s.mu.Unlock()
	if broken != nil {
		s.teardown(false)
		return s.r.fail(fmt.Errorf("subscription: %w", broken))
	}

	if err := s.r.ensure(ctx); err != nil {
		s.teardown(false)
		return err
	}

	sig := configSignature(machines)
	if s.sub != nil && s.client == s.r.client && s.sig == sig {
		// Subscription in place; make sure the session still answers.
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := s.r.client.Read(rctx, &ua.ReadRequest{NodesToRead: []*ua.ReadValueID{{NodeID: serverCurrentTime, AttributeID: ua.AttributeIDValue}}})
		cancel()
		if err != nil {
			s.teardown(false)
			return s.r.fail(fmt.Errorf("session check: %w", err))
		}
		return nil
	}

	s.teardown(s.client == s.r.client)
	if err := s.create(ctx, machines); err != nil {
		s.teardown(false)
		return s.r.fail(err)
	}
	s.sig = sig
	return nil
}

// teardown stops the consumer and forgets the subscription. With deleteOnServer
// the subscription is also deleted on the server (only meaningful while the
// same session is still connected).
func (s *Subscriber) teardown(deleteOnServer bool) {
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	if s.sub != nil && deleteOnServer && s.r.Connected() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := s.sub.Cancel(ctx); err != nil {
			log.Printf("[opcua] delete subscription: %v", err)
		}
		cancel()
	}
	s.sub = nil
	s.client = nil
	s.nodes = nil
	s.mu.Lock()
	s.latest = map[uint32]*subValue{}
	s.dirty = map[uint32]Reading{}
	s.broken = nil
	s.mu.Unlock()
}

func (s *Subscriber) create(ctx context.Context, machines []RemoteMachine) error {
	s.invalid = nil
	s.nodes = nil
	for _, m := range machines {
		for _, n := range m.Nodes {
			id, err := s.r.parseNode(n.NodeID)
			if err != nil {
				s.invalid = append(s.invalid, NodeProblem{m.MachineCode, n.MetricKey, n.NodeID, "invalid node ID: " + err.Error()})
				continue
			}
			s.nodes = append(s.nodes, pendingNode{m, n, id})
		}
	}
	if len(s.nodes) == 0 {
		s.client = s.r.client
		s.createdAt = time.Now()
		return nil
	}

	notifs := make(chan *opcua.PublishNotificationData, 1024)
	sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	sub, err := s.r.client.Subscribe(sctx, &opcua.SubscriptionParameters{Interval: s.sampling}, notifs)
	if err != nil {
		return fmt.Errorf("create subscription: %w", err)
	}
	s.sub = sub
	s.client = s.r.client
	s.createdAt = time.Now()

	consumerCtx, stop := context.WithCancel(context.Background())
	s.stop = stop
	go s.consume(consumerCtx, notifs, s.nodes)

	var filter *ua.ExtensionObject
	if s.deadbandType != 0 {
		filter = ua.NewExtensionObject(&ua.DataChangeFilter{
			Trigger:       ua.DataChangeTriggerStatusValue,
			DeadbandType:  uint32(s.deadbandType),
			DeadbandValue: s.deadband,
		})
	}
	request := func(h uint32, withFilter bool) *ua.MonitoredItemCreateRequest {
		req := opcua.NewMonitoredItemCreateRequestWithDefaults(s.nodes[h].id, ua.AttributeIDValue, h)
		req.RequestedParameters.SamplingInterval = float64(s.sampling.Milliseconds())
		req.RequestedParameters.QueueSize = 1 // only the latest value matters
		if withFilter && filter != nil {
			req.RequestedParameters.Filter = filter
		}
		return req
	}

	ts := ua.TimestampsToReturnBoth
	refused, filterRefused := 0, 0
	for start := 0; start < len(s.nodes); start += monitorChunk {
		end := min(start+monitorChunk, len(s.nodes))
		reqs := make([]*ua.MonitoredItemCreateRequest, 0, end-start)
		for h := start; h < end; h++ {
			reqs = append(reqs, request(uint32(h), true))
		}
		res, err := sub.Monitor(sctx, ts, reqs...)
		if err != nil {
			return fmt.Errorf("create monitored items: %w", err)
		}
		if len(res.Results) != len(reqs) {
			return fmt.Errorf("create monitored items: expected %d results, got %d", len(reqs), len(res.Results))
		}

		var retry []*ua.MonitoredItemCreateRequest
		for i, r := range res.Results {
			if r.StatusCode == ua.StatusOK {
				continue
			}
			h := uint32(start + i)
			if filter != nil {
				retry = append(retry, request(h, false))
				continue
			}
			refused++
			s.setProblem(h, "server refused to monitor this node: "+r.StatusCode.Error())
		}
		if len(retry) > 0 {
			// Typically a percent deadband on a node without an EURange: monitor without the filter.
			res2, err := sub.Monitor(sctx, ts, retry...)
			if err != nil {
				return fmt.Errorf("create monitored items: %w", err)
			}
			for i, r := range res2.Results {
				h := retry[i].RequestedParameters.ClientHandle
				if r.StatusCode == ua.StatusOK {
					filterRefused++
					continue
				}
				refused++
				s.setProblem(h, "server refused to monitor this node: "+r.StatusCode.Error())
			}
		}
	}

	msg := fmt.Sprintf("[opcua] subscribed to %d node(s), publishing every %s", len(s.nodes)-refused, sub.RevisedPublishingInterval)
	if filter != nil {
		kind := "absolute"
		if s.deadbandType == ua.DeadbandTypePercent {
			kind = "percent"
		}
		msg += fmt.Sprintf(", %s deadband %g", kind, s.deadband)
		if filterRefused > 0 {
			msg += fmt.Sprintf(" (not accepted for %d node(s), monitoring them without it)", filterRefused)
		}
	}
	if refused > 0 {
		msg += fmt.Sprintf("; %d node(s) refused", refused)
	}
	log.Print(msg)
	return nil
}

func (s *Subscriber) setProblem(h uint32, msg string) {
	s.mu.Lock()
	s.latest[h] = &subValue{err: msg}
	s.mu.Unlock()
}

// consume applies notifications for one subscription until stopped.
func (s *Subscriber) consume(ctx context.Context, notifs <-chan *opcua.PublishNotificationData, nodes []pendingNode) {
	for {
		select {
		case <-ctx.Done():
			return
		case n := <-notifs:
			if n == nil {
				continue
			}
			if n.Error != nil {
				s.markBroken(n.Error)
				continue
			}
			switch v := n.Value.(type) {
			case *ua.DataChangeNotification:
				s.apply(ctx, v, nodes)
			case *ua.StatusChangeNotification:
				if v.Status != ua.StatusOK {
					s.markBroken(fmt.Errorf("server reported subscription status %s", v.Status.Error()))
				}
			}
		}
	}
}

func (s *Subscriber) markBroken(err error) {
	s.mu.Lock()
	if s.broken == nil {
		s.broken = err
	}
	s.mu.Unlock()
}

func (s *Subscriber) apply(ctx context.Context, dc *ua.DataChangeNotification, nodes []pendingNode) {
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil { // late notification from a subscription that was replaced
		return
	}
	for _, item := range dc.MonitoredItems {
		if item == nil || int(item.ClientHandle) >= len(nodes) {
			continue
		}
		h := item.ClientHandle
		p := nodes[h]
		dv := item.Value
		if dv == nil || dv.Status != ua.StatusOK {
			msg := "no value"
			if dv != nil {
				msg = dv.Status.Error()
			}
			s.latest[h] = &subValue{err: msg}
			delete(s.dirty, h)
			continue
		}
		var raw any
		if dv.Value != nil {
			raw = dv.Value.Value()
		}
		f, numeric := toFloat(raw)
		if !numeric {
			s.latest[h] = &subValue{err: fmt.Sprintf("value is not numeric (%T)", raw)}
			delete(s.dirty, h)
			continue
		}
		ts := now
		if s.r.useSourceTS && !dv.SourceTimestamp.IsZero() && dv.SourceTimestamp.Before(now.Add(5*time.Minute)) {
			ts = dv.SourceTimestamp.UTC()
		}
		rd := Reading{MachineID: p.machine.MachineID, MetricKey: p.node.MetricKey, Value: f, Ts: ts, Unit: p.node.Unit}
		s.latest[h] = &subValue{reading: rd, good: true}
		s.dirty[h] = rd
	}
}

// liveSender posts changed values about once a second. Live values are only
// useful right away, so a failed send is dropped (with a pause) instead of buffered.
func liveSender(ctx context.Context, api *API, sub *Subscriber, st *stats) {
	t := time.NewTicker(liveSendInterval)
	defer t.Stop()
	var pauseUntil time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		live := sub.TakeLive()
		if len(live) == 0 || time.Now().Before(pauseUntil) {
			continue
		}
		for start := 0; start < len(live); start += pushBatch {
			end := min(start+pushBatch, len(live))
			rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, _, err := api.Ingest(rctx, live[start:end])
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				// The uploader logs backend problems; just back off here.
				var he *httpError
				if !errors.As(err, &he) || retryable(err) {
					pauseUntil = time.Now().Add(15 * time.Second)
				}
				break
			}
			st.liveSent.Add(int64(end - start))
		}
	}
}
