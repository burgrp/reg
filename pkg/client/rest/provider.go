package rest

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"time"
)

// providerJoinDebounce is the pause before a poll starts for new providers, so
// that one poll covers a burst of registrations.
const providerJoinDebounce = 50 * time.Millisecond

// Provide implements client.Client.Provide
func (c *Client) Provide(ctx context.Context, name string, value any, metadata map[string]any, ttl time.Duration) (chan<- any, <-chan any, error) {
	c.providerMu.Lock()
	defer c.providerMu.Unlock()
	if ttl <= 0 || ttl/2 <= 0 {
		return nil, nil, fmt.Errorf("ttl must be positive")
	}
	if _, exists := c.providerSubs[name]; exists {
		return nil, nil, fmt.Errorf("register %q already has an active provider", name)
	}

	// Create subscription with its own context
	subCtx, subCancel := context.WithCancel(context.Background())
	sub := &providerSubscription{
		ctx:            subCtx,
		cancel:         subCancel,
		name:           name,
		currentValue:   value,
		metadata:       metadata,
		ttl:            ttl,
		updates:        make(chan any, 1),
		changeRequests: make(chan any, 1),
	}
	c.providerSubs[name] = sub

	// Set initial value
	c.providerClient.SetRegister(ctx, name, value, metadata, ttl) // Ignore error for initial set

	// Start the batch poller, or tell the running one that a provider joined.
	if c.providerBatchCtx == nil {
		c.providerBatchCtx, c.providerBatchCxl = context.WithCancel(context.Background())
		c.providerJoined = make(chan struct{}, 1)
		go c.providerBatchPoller(c.providerBatchCtx, c.providerJoined)
	} else {
		select {
		case c.providerJoined <- struct{}{}:
		default:
		}
	}

	// Serialize updates and TTL refreshes so an older write can never complete last.
	sub.wg.Add(1)
	go c.handleProviderWrites(ctx, sub)

	// Handle cleanup on context cancel
	go func() {
		<-ctx.Done()
		c.providerMu.Lock()
		if c.providerSubs[name] == sub {
			delete(c.providerSubs, name)
		}
		c.providerMu.Unlock()

		// Cancel subscription context to signal senders to stop
		sub.cancel()

		// Wait for all active senders to finish before closing channels
		sub.wg.Wait()
		close(sub.updates)
		close(sub.changeRequests)

		// Stop batch poller if no more subscriptions
		c.providerMu.Lock()
		if len(c.providerSubs) == 0 && c.providerBatchCxl != nil {
			c.providerBatchCxl()
			c.providerBatchCtx = nil
			c.providerBatchCxl = nil
		}
		c.providerMu.Unlock()
	}()

	return sub.updates, sub.changeRequests, nil
}

// providerPollResult is the outcome of one change-request poll.
type providerPollResult struct {
	requests map[string]any
	err      error
}

// providerBatchPoller polls for change requests for all provider subscriptions,
// one long poll at a time.
//
// A provider that joins while a poll is in flight starts a new poll for all
// names after providerJoinDebounce. The outdated poll is not cancelled: the
// registry removes a request from its queue when it answers, so an aborted
// answer would lose the request. The outdated poll finishes in the background
// and delivers what it receives.
func (c *Client) providerBatchPoller(ctx context.Context, joined <-chan struct{}) {
	for {
		names := c.providerNames(ctx)
		if names == nil {
			return
		}
		result := c.startProviderPoll(ctx, names)
	wait:
		for {
			select {
			case <-ctx.Done():
				return
			case r := <-result:
				if r.err != nil {
					select {
					case <-ctx.Done():
						return
					case <-time.After(1 * time.Second): // Back off on error
					}
					break wait
				}
				c.deliverChangeRequests(r.requests)
				break wait
			case <-joined:
				select {
				case <-ctx.Done():
					return
				case <-time.After(providerJoinDebounce):
				}
				current := c.providerNames(ctx)
				if current == nil {
					return
				}
				if slices.Equal(current, names) {
					continue
				}
				outdated := result
				go func() {
					select {
					case r := <-outdated:
						if r.err == nil {
							c.deliverChangeRequests(r.requests)
						}
					case <-ctx.Done():
					}
				}()
				names = current
				result = c.startProviderPoll(ctx, names)
			}
		}
	}
}

// providerNames returns the sorted names of all providers. With no providers
// it retires the poller of ctx and returns nil, so that the next Provide starts
// a new poller.
func (c *Client) providerNames(ctx context.Context) []string {
	c.providerMu.Lock()
	defer c.providerMu.Unlock()
	if len(c.providerSubs) == 0 {
		if c.providerBatchCtx == ctx {
			c.providerBatchCxl()
			c.providerBatchCtx = nil
			c.providerBatchCxl = nil
		}
		return nil
	}
	names := make([]string, 0, len(c.providerSubs))
	for name := range c.providerSubs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// startProviderPoll starts one long poll for names with the current interval.
func (c *Client) startProviderPoll(ctx context.Context, names []string) <-chan providerPollResult {
	pollInterval := c.ProviderPollInterval
	if pollInterval <= 0 {
		pollInterval = 30 * time.Second
	}
	result := make(chan providerPollResult, 1)
	go func() {
		requests, err := c.providerClient.GetChangeRequests(ctx, names, pollInterval)
		result <- providerPollResult{requests: requests, err: err}
	}()
	return result
}

// deliverChangeRequests hands polled change requests to their subscribers.
func (c *Client) deliverChangeRequests(requests map[string]any) {
	c.providerMu.Lock()
	defer c.providerMu.Unlock()
	for name, value := range requests {
		if sub, exists := c.providerSubs[name]; exists {
			sub.wg.Add(1)
			go func(s *providerSubscription, val any) {
				defer s.wg.Done()
				select {
				case s.changeRequests <- val:
				case <-s.ctx.Done():
					// Subscription is being torn down, don't send
				default:
					// Channel full, skip
				}
			}(sub, value)
		}
	}
}

// handleProviderWrites serializes explicit updates and automatic TTL refreshes.
func (c *Client) handleProviderWrites(ctx context.Context, sub *providerSubscription) {
	defer sub.wg.Done()
	ticker := time.NewTicker(sub.ttl / 2)
	defer ticker.Stop()

	currentValue := sub.currentValue
	for {
		select {
		case <-ctx.Done():
			return
		case value, ok := <-sub.updates:
			if !ok {
				return
			}
			currentValue = value
			c.providerMu.Lock()
			if c.providerSubs[sub.name] == sub {
				sub.currentValue = value
			}
			c.providerMu.Unlock()
			c.providerClient.SetRegister(ctx, sub.name, currentValue, sub.metadata, sub.ttl)
		case <-ticker.C:
			c.providerClient.SetRegister(ctx, sub.name, currentValue, sub.metadata, sub.ttl)
		}
	}
}
