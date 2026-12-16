package pulsegce

import (
	"context"
	"errors"
	"slices"
	"sync"

	api "github.com/colony-2/pulse-provider-api"
)

type subscription struct {
	stop   context.CancelCauseFunc
	done   chan struct{}
	mu     sync.Mutex
	result api.ListenerResult
}

type listenerLaunch struct {
	id      string
	tracked bool
}

var listenerSources = [...]api.LogSource{api.LogSourceLaunch, api.LogSourceStdout, api.LogSourceStderr}

func (sub *subscription) Stop()                 { sub.stop(api.ErrStopListening) }
func (sub *subscription) Done() <-chan struct{} { return sub.done }
func (sub *subscription) Coverage() []api.SourceStatus {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	return slices.Clone(sub.result.Coverage)
}
func (sub *subscription) Wait(ctx context.Context) (api.ListenerResult, error) {
	select {
	case <-ctx.Done():
		return api.ListenerResult{}, ctx.Err()
	case <-sub.done:
		sub.mu.Lock()
		defer sub.mu.Unlock()
		result := sub.result
		result.Coverage = slices.Clone(result.Coverage)
		return result, nil
	}
}

func (provider *Provider) subscribe(options api.ListenOptions, launches []listenerLaunch) api.LogSubscription {
	parent := options.Context
	if parent == nil {
		parent = context.Background()
	}
	ctx, stop := context.WithCancelCause(parent)
	var cancel context.CancelFunc = func() {}
	if options.Duration > 0 {
		ctx, cancel = context.WithTimeout(ctx, options.Duration)
	}
	sub := &subscription{stop: stop, done: make(chan struct{}), result: api.ListenerResult{Coverage: []api.SourceStatus{}}}
	identifier, _, _ := randomFence()
	next := make([]string, len(launches))
	finished := make([]bool, len(launches))
	remaining := 0
	for index, launch := range launches {
		state := api.SourceUnavailable
		if launch.tracked {
			state = api.SourcePending
			if provider.cloud == nil {
				next[index] = token(provider.store.cursorScope(launch.id), launch.id, 1)
			}
			remaining++
		} else {
			finished[index] = true
		}
		for _, source := range listenerSources {
			coverage := state
			if provider.cloud != nil && source != api.LogSourceLaunch {
				coverage = api.SourceUnavailable
			}
			sub.result.Coverage = append(sub.result.Coverage, api.SourceStatus{LaunchID: launch.id, Source: source, State: coverage})
		}
	}
	go func() {
		defer close(sub.done)
		defer cancel()
		defer stop(nil)
		finish := func(reason api.ListenerReason, cause error) {
			sub.mu.Lock()
			defer sub.mu.Unlock()
			for index := range sub.result.Coverage {
				source := &sub.result.Coverage[index]
				if source.State == api.SourcePending || source.State == api.SourceActive {
					source.State = api.SourceInterrupted
				}
			}
			sub.result.Reason = reason
			sub.result.Cause = cause
		}
		change := func(index int, only api.LogSource, update func(*api.SourceStatus)) {
			sub.mu.Lock()
			defer sub.mu.Unlock()
			start := index * len(listenerSources)
			coverage := sub.result.Coverage[start : start+len(listenerSources)]
			for offset := range coverage {
				if only == "" || coverage[offset].Source == only {
					update(&coverage[offset])
				}
			}
		}
		if options.OnLog == nil || options.Duration < 0 {
			finish(api.ListenerProtocolError, api.ErrLogProtocol)
			return
		}
		for remaining > 0 {
			immediate := false
			for index, launch := range launches {
				id := launch.id
				if finished[index] || ctx.Err() != nil {
					continue
				}
				page, err := provider.GetLaunchLog(ctx, api.LaunchLogRequest{LaunchID: id, PageToken: next[index], PageSize: 32})
				if err != nil {
					if ctx.Err() != nil {
						break
					}
					if provider.cloud != nil && errors.Is(err, api.ErrLaunchLogNotFound) {
						continue
					}
					state := api.SourceInterrupted
					reason := api.ListenerSourceError
					if errors.Is(err, api.ErrLaunchLogNotFound) {
						state = api.SourceUnavailable
						reason = api.ListenerSourceUnavailable
					}
					change(index, "", func(source *api.SourceStatus) { source.State = state; source.Cause = api.ErrLogSource })
					finish(reason, api.ErrLogSource)
					return
				}
				for _, record := range page.Records {
					if ctx.Err() != nil {
						break
					}
					entry := api.LaunchLog{LaunchID: id, SubscriptionID: identifier, Sequence: record.Sequence, Timestamp: record.Timestamp, Source: record.Source, Data: record.Data}
					change(index, record.Source, func(source *api.SourceStatus) { source.State = api.SourceActive; source.LastSequence = record.Sequence })
					result := make(chan error, 1)
					go func() { result <- options.OnLog(ctx, entry) }()
					select {
					case <-ctx.Done():
					case err := <-result:
						if errors.Is(err, api.ErrStopListening) {
							finish(api.ListenerStopped, nil)
							return
						}
						if err != nil {
							finish(api.ListenerError, api.ErrLogDelivery)
							return
						}
					}
				}
				if ctx.Err() != nil {
					break
				}
				next[index] = page.NextPageToken
				immediate = immediate || page.HasMore
				if page.Finalized && !page.HasMore {
					finished[index] = true
					remaining--
					change(index, "", func(source *api.SourceStatus) {
						source.Closed = true
						source.State = api.SourceClosed
						if page.Incomplete {
							source.State = api.SourceInterrupted
							source.Cause = api.ErrLogSource
						}
					})
				}
			}
			if remaining == 0 {
				break
			}
			if ctx.Err() != nil || !immediate && !wait(ctx, provider.cfg.Poll) {
				switch {
				case errors.Is(context.Cause(ctx), api.ErrStopListening):
					finish(api.ListenerStopped, nil)
				case errors.Is(ctx.Err(), context.DeadlineExceeded) && parent.Err() == nil && options.Duration > 0:
					finish(api.ListenerDurationElapsed, nil)
				case errors.Is(ctx.Err(), context.DeadlineExceeded):
					finish(api.ListenerContextDeadline, ctx.Err())
				default:
					finish(api.ListenerContextCanceled, ctx.Err())
				}
				return
			}
		}
		finish(api.ListenerSourcesClosed, nil)
	}()
	return sub
}
