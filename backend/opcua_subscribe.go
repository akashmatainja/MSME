package main

// Subscription mode for the built-in OPC UA client (OPCUA_MODE=subscribe).
//
// Instead of reading every node each second, one OPC UA subscription with a
// monitored item per target lets the server report only changed values
// (sampled every OPCUA_SAMPLING_MS, changes below OPCUA_DEADBAND ignored).
// opcuaLoop still ticks every second:
//
//   every 1 s   values that changed since the last tick → queue.Publish (live only)
//   every 10 s  the latest value of every target, timestamped now, Store: true,
//               so storage and alerts keep their rate and unchanged values stay fresh;
//               plus a cheap read to confirm the session is alive
//
// A subscription error, a failed session check or a changed target list
// tears the subscription down; it is recreated on the next tick.

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/companyuser/backend/config"
	"github.com/companyuser/backend/queue"
	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

const opcMonitorChunk = 500

// opcServerTime is Server_ServerStatus_CurrentTime (ns=0;i=2258).
var opcServerTime = ua.NewNumericNodeID(0, 2258)

type opcValue struct {
	value float64
	ts    time.Time
}

type opcSub struct {
	client  *opcua.Client
	sub     *opcua.Subscription
	stop    context.CancelFunc
	sig     string
	targets []opcTarget // index = monitored item client handle

	mu     sync.Mutex
	latest map[uint32]opcValue
	dirty  map[uint32]opcValue
	broken error
}

func newOPCSub() *opcSub {
	return &opcSub{latest: map[uint32]opcValue{}, dirty: map[uint32]opcValue{}}
}

func opcTargetsSignature(targets []opcTarget) string {
	var b strings.Builder
	for _, t := range targets {
		b.WriteString(t.machineID.String() + "|" + t.metricKey + "|" + t.nodeStr + "|" + t.unit + "\n")
	}
	return b.String()
}

// takeBroken returns (and clears) an error reported by the subscription.
func (s *opcSub) takeBroken() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.broken
	s.broken = nil
	return err
}

// reset forgets the subscription; deleteOnServer also deletes it on the
// server (only when the session is still connected).
func (s *opcSub) reset(deleteOnServer bool) {
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
	if s.sub != nil && deleteOnServer && s.client != nil && s.client.State() == opcua.Connected {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := s.sub.Cancel(ctx); err != nil {
			log.Printf("[OPCUA] delete subscription: %v", err)
		}
		cancel()
	}
	s.sub, s.client, s.sig, s.targets = nil, nil, "", nil
	s.mu.Lock()
	s.latest = map[uint32]opcValue{}
	s.dirty = map[uint32]opcValue{}
	s.broken = nil
	s.mu.Unlock()
}

// ensure makes sure a subscription for targets exists on client.
func (s *opcSub) ensure(ctx context.Context, client *opcua.Client, targets []opcTarget) error {
	sig := opcTargetsSignature(targets)
	if s.sub != nil && s.client == client && s.sig == sig {
		return nil
	}
	s.reset(s.client == client)

	notifs := make(chan *opcua.PublishNotificationData, 1024)
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	sampling := time.Duration(config.Cfg.OPCUASamplingMs) * time.Millisecond
	sub, err := client.Subscribe(cctx, &opcua.SubscriptionParameters{Interval: sampling}, notifs)
	if err != nil {
		return fmt.Errorf("create subscription: %w", err)
	}
	consumerCtx, stop := context.WithCancel(context.Background())
	s.client, s.sub, s.stop, s.sig, s.targets = client, sub, stop, sig, targets
	go s.consume(consumerCtx, notifs, targets)

	var filter *ua.ExtensionObject
	if config.Cfg.OPCUADeadband > 0 {
		filter = ua.NewExtensionObject(&ua.DataChangeFilter{
			Trigger:       ua.DataChangeTriggerStatusValue,
			DeadbandType:  uint32(ua.DeadbandTypeAbsolute),
			DeadbandValue: config.Cfg.OPCUADeadband,
		})
	}
	request := func(h uint32, withFilter bool) *ua.MonitoredItemCreateRequest {
		req := opcua.NewMonitoredItemCreateRequestWithDefaults(targets[h].nodeID, ua.AttributeIDValue, h)
		req.RequestedParameters.SamplingInterval = float64(config.Cfg.OPCUASamplingMs)
		req.RequestedParameters.QueueSize = 1
		if withFilter && filter != nil {
			req.RequestedParameters.Filter = filter
		}
		return req
	}

	refused := 0
	for start := 0; start < len(targets); start += opcMonitorChunk {
		end := min(start+opcMonitorChunk, len(targets))
		reqs := make([]*ua.MonitoredItemCreateRequest, 0, end-start)
		for h := start; h < end; h++ {
			reqs = append(reqs, request(uint32(h), true))
		}
		res, err := sub.Monitor(cctx, ua.TimestampsToReturnNeither, reqs...)
		if err != nil {
			return fmt.Errorf("create monitored items: %w", err)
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
			log.Printf("[OPCUA] %s/%s: server refused to monitor %s: %v", targets[h].code, targets[h].metricKey, targets[h].nodeStr, r.StatusCode)
		}
		if len(retry) > 0 {
			res2, err := sub.Monitor(cctx, ua.TimestampsToReturnNeither, retry...)
			if err != nil {
				return fmt.Errorf("create monitored items: %w", err)
			}
			for i, r := range res2.Results {
				if r.StatusCode == ua.StatusOK {
					continue
				}
				h := retry[i].RequestedParameters.ClientHandle
				refused++
				log.Printf("[OPCUA] %s/%s: server refused to monitor %s: %v", targets[h].code, targets[h].metricKey, targets[h].nodeStr, r.StatusCode)
			}
		}
	}
	log.Printf("[OPCUA] subscribed to %d node(s), publishing every %s (deadband %g)", len(targets)-refused, sub.RevisedPublishingInterval, config.Cfg.OPCUADeadband)
	return nil
}

func (s *opcSub) consume(ctx context.Context, notifs <-chan *opcua.PublishNotificationData, targets []opcTarget) {
	for {
		select {
		case <-ctx.Done():
			return
		case n := <-notifs:
			if n == nil {
				continue
			}
			if n.Error != nil {
				s.fail(n.Error)
				continue
			}
			switch v := n.Value.(type) {
			case *ua.DataChangeNotification:
				s.apply(ctx, v, targets)
			case *ua.StatusChangeNotification:
				if v.Status != ua.StatusOK {
					s.fail(fmt.Errorf("server reported subscription status %v", v.Status))
				}
			}
		}
	}
}

func (s *opcSub) fail(err error) {
	s.mu.Lock()
	if s.broken == nil {
		s.broken = err
	}
	s.mu.Unlock()
}

func (s *opcSub) apply(ctx context.Context, dc *ua.DataChangeNotification, targets []opcTarget) {
	now := time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil { // late notification from a replaced subscription
		return
	}
	for _, item := range dc.MonitoredItems {
		if item == nil || int(item.ClientHandle) >= len(targets) {
			continue
		}
		h := item.ClientHandle
		dv := item.Value
		if dv == nil || dv.Status != ua.StatusOK || dv.Value == nil {
			delete(s.latest, h) // bad quality: stop reporting until a good value arrives
			delete(s.dirty, h)
			continue
		}
		f, ok := opcToFloat(dv.Value.Value())
		if !ok {
			delete(s.latest, h)
			delete(s.dirty, h)
			continue
		}
		v := opcValue{value: f, ts: now}
		s.latest[h] = v
		s.dirty[h] = v
	}
}

func (s *opcSub) reading(h uint32, v opcValue, store bool) queue.Reading {
	t := s.targets[h]
	return queue.Reading{
		MachineID: t.machineID, CompanyID: t.companyID, MetricKey: t.metricKey,
		Value: v.value, Ts: v.ts, Unit: t.unit, Source: "opcua_real", Store: store,
		Meta: map[string]any{"unit": t.unit, "source": "opcua_real", "node_id": t.nodeStr},
	}
}

// live returns the values that changed since the last call (not stored).
func (s *opcSub) live() []queue.Reading {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]queue.Reading, 0, len(s.dirty))
	for h, v := range s.dirty {
		out = append(out, s.reading(h, v, false))
	}
	s.dirty = map[uint32]opcValue{}
	return out
}

// snapshot returns the latest value of every target, timestamped ts, for storage.
func (s *opcSub) snapshot(ts time.Time) []queue.Reading {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]queue.Reading, 0, len(s.latest))
	for h, v := range s.latest {
		v.ts = ts
		out = append(out, s.reading(h, v, true))
	}
	s.dirty = map[uint32]opcValue{}
	return out
}

// checkSession reads the server clock to confirm the session still answers.
func checkOPCSession(ctx context.Context, client *opcua.Client) error {
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := client.Read(rctx, &ua.ReadRequest{NodesToRead: []*ua.ReadValueID{{NodeID: opcServerTime, AttributeID: ua.AttributeIDValue}}})
	return err
}
