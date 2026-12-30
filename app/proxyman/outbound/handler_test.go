package outbound_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xtls/xray-core/app/outbound"
	"github.com/xtls/xray-core/app/policy"
	"github.com/xtls/xray-core/app/proxyman"
	. "github.com/xtls/xray-core/app/proxyman/outbound"
	"github.com/xtls/xray-core/app/stats"
	"github.com/xtls/xray-core/common/serial"
	core "github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/proxy/freedom"
	"github.com/xtls/xray-core/transport/internet/stat"
)

func TestInterfaces(t *testing.T) {
	_ = outbound.Handler(new(Handler))
	var _ outbound.Manager = new(Manager)
}

func TestOutboundWithoutStatCounter(t *testing.T) {
	config := &core.Config{
		App: []*serial.TypedMessage{
			serial.ToTypedMessage(&stats.Config{}),
			serial.ToTypedMessage(&policy.Config{
				System: &policy.SystemPolicy{
					Stats: &policy.SystemPolicy_Stats{
						InboundUplink: true,
					},
				},
			}),
		},
	}

	config.Outbound = []*core.OutboundHandlerConfig{{
		Tag:           "tag",
		ProxySettings: serial.ToTypedMessage(&freedom.Config{Firewall: []*freedom.FirewallConfig{{Action: freedom.RuleAction_Allow}}}),
	}}
	v, err := core.New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	h := v.Outbound.GetHandler("tag").(*Handler)
	conn := h.WrapStatConn(nil)
	_, ok := conn.(*stat.CounterConnection)
	if ok {
		t.Errorf("Expected conn to not be CounterConnection")
	}
}

func TestOutboundWithStatCounter(t *testing.T) {
	config := &core.Config{
		App: []*serial.TypedMessage{
			serial.ToTypedMessage(&stats.Config{}),
			serial.ToTypedMessage(&policy.Config{
				System: &policy.SystemPolicy{
					Stats: &policy.SystemPolicy_Stats{
						OutboundUplink:   true,
						OutboundDownlink: true,
					},
				},
			}),
		},
	}

	config.Outbound = []*core.OutboundHandlerConfig{{
		Tag:           "tag",
		ProxySettings: serial.ToTypedMessage(&freedom.Config{Firewall: []*freedom.FirewallConfig{{Action: freedom.RuleAction_Allow}}}),
	}}
	v, err := core.New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	h := v.Outbound.GetHandler("tag").(*Handler)
	conn := h.WrapStatConn(nil)
	_, ok := conn.(*stat.CounterConnection)
	if !ok {
		t.Errorf("Expected conn to be CounterConnection")
	}
}

type selectorTestHandler struct {
	outbound.Handler
	tag string
}

func (h *selectorTestHandler) Tag() string  { return h.tag }
func (h *selectorTestHandler) Start() error { return nil }
func (h *selectorTestHandler) Close() error { return nil }

func TestSelectionTracksAddedAndRemovedOutboundsDuringConcurrentReads(t *testing.T) {
	manager, err := New(context.Background(), &proxyman.OutboundConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := manager.AddHandler(ctx, &selectorTestHandler{tag: "node.anchor"}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				for _, tag := range manager.Select([]string{"node."}) {
					if !strings.HasPrefix(tag, "node.") {
						t.Errorf("unrelated outbound selected: %q", tag)
						return
					}
				}
			}
		})
	}
	defer func() {
		close(done)
		readers.Wait()
	}()
	for i := range 1000 {
		tag := fmt.Sprintf("node.%d", i)
		if err := manager.AddHandler(ctx, &selectorTestHandler{tag: tag}); err != nil {
			t.Fatal(err)
		}
		current := manager.Select([]string{"node."})
		if len(current) != 2 || (current[0] != tag && current[1] != tag) {
			t.Fatalf("added outbound unavailable to balancer: %v", current)
		}
		if err := manager.RemoveHandler(ctx, tag); err != nil {
			t.Fatal(err)
		}
		current = manager.Select([]string{"node."})
		if len(current) != 1 || current[0] != "node.anchor" {
			t.Fatalf("removed outbound remains selectable: %v", current)
		}
	}
}

func TestTagsCache(t *testing.T) {
	test_duration := 10 * time.Second
	threads_num := 50
	delay := 10 * time.Millisecond
	tags_prefix := "node"

	tags := sync.Map{}
	counter := atomic.Uint64{}

	instance, err := core.New(&core.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = instance.Close() })
	ctx := context.Background()
	ohm := instance.Outbound

	var stop_add_rm atomic.Bool
	wg_add_rm := sync.WaitGroup{}
	addHandlers := func() {
		defer wg_add_rm.Done()
		for !stop_add_rm.Load() {
			time.Sleep(delay)
			idx := counter.Add(1)
			tag := fmt.Sprintf("%s%d", tags_prefix, idx)
			cfg := &core.OutboundHandlerConfig{
				Tag:           tag,
				ProxySettings: serial.ToTypedMessage(&freedom.Config{Firewall: []*freedom.FirewallConfig{{Action: freedom.RuleAction_Allow}}}),
			}
			if err := core.AddOutboundHandler(instance, cfg); err == nil {
				tags.Store(tag, nil)
			} else {
				t.Error("failed to create handler:", tag)
			}
		}
	}

	rmHandlers := func() {
		defer wg_add_rm.Done()
		for !stop_add_rm.Load() {
			time.Sleep(delay)
			tags.Range(func(key interface{}, value interface{}) bool {
				if _, ok := tags.LoadAndDelete(key); ok {
					ohm.RemoveHandler(ctx, key.(string))
					return false
				}
				return true
			})
		}
	}

	selectors := []string{tags_prefix}
	wg_get := sync.WaitGroup{}
	var stop_get atomic.Bool
	getTags := func() {
		defer wg_get.Done()
		for !stop_get.Load() {
			time.Sleep(delay)
			_ = ohm.Select(selectors)
		}
	}

	for i := 0; i < threads_num; i++ {
		wg_add_rm.Add(2)
		go rmHandlers()
		go addHandlers()
		wg_get.Add(1)
		go getTags()
	}

	time.Sleep(test_duration)
	stop_add_rm.Store(true)
	wg_add_rm.Wait()
	stop_get.Store(true)
	wg_get.Wait()
}
