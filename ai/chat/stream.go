// 消费事件、最终结果、取消与关闭。

package chat

import (
	"bytes"
	"context"
	"errors"
	"slices"

	"github.com/SIONLabx/sion-core/ai/usage"
)

// ErrStreamClosed 表示调用方在流尚未被消费到终点前主动调用了 Close。
var ErrStreamClosed = errors.New("chat: stream closed before completion")

// Stream 表示单消费者拉取式对话流。
// 调用方既可通过 Next / Event 逐条读取增量事件后再调用 Result，
// 也可跳过 Next 直接调用 Result 由流自行读取至结束；打开成功后均须调用 Close 释放底层资源。
type Stream interface {
	Next() bool
	Event() Event
	Result() (Response, error)
	Close() error
}

// StreamHooks 定义构造单消费者拉取式 Stream 所需的底层协议回调。
type StreamHooks struct {
	// Step 在待发事件队列为空且流尚未结束时被调用，用于推进一次底层读取（例如读一帧 SSE）。
	// Step 可通过 emit 推入 0、1 或多条 Event。
	// 返回 (false, nil) 表示流仍在进行；返回 (true, nil) 表示流已按协议正常到达终点；
	// 返回非 nil err 表示流中途失败。Step 为 nil 时表示无增量事件流（Next 直接返回 false，由 Result 直接调用 Build）。
	Step func(emit func(Event)) (done bool, err error)

	// Build 在消费者抵达流终点、遇到错误、直接调用 Result 排空、或在完成前提前调用 Close 时至多调用一次，
	// 用于生成最终或部分 Response。
	// cause 为 nil 表示正常完成；非 nil 表示终止原因（底层错误、ctx.Err() 或提前关闭时的 ErrStreamClosed）。
	// Build 可对 cause 做协议层错误包装（如包装为 *aierr.Error）；当 cause != nil 且 Build 返回 nil 错误时，驱动器兜底保留 cause。
	Build func(cause error) (Response, error)

	// Close 同步释放底层传输资源（如调用子 context 的 cancel 并关闭 http.Response.Body），至多在首次 stream.Close() 时执行一次。
	Close func() error
}

type pullStream struct {
	ctx       context.Context
	hooks     StreamHooks
	queue     []Event
	curr      Event
	stepDone  bool
	stepErr   error
	finalized bool
	closed    bool
	resp      Response
	err       error
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneUsage(u *usage.Usage) *usage.Usage {
	if u == nil {
		return nil
	}
	return &usage.Usage{
		InputTokens:      cloneInt64Ptr(u.InputTokens),
		OutputTokens:     cloneInt64Ptr(u.OutputTokens),
		TotalTokens:      cloneInt64Ptr(u.TotalTokens),
		CacheReadTokens:  cloneInt64Ptr(u.CacheReadTokens),
		CacheWriteTokens: cloneInt64Ptr(u.CacheWriteTokens),
		ReasoningTokens:  cloneInt64Ptr(u.ReasoningTokens),
		GeneratedImages:  cloneInt64Ptr(u.GeneratedImages),
		Raw:              bytes.Clone(u.Raw),
	}
}

func cloneEvent(ev Event) Event {
	if ev.Usage != nil {
		ev.Usage = cloneUsage(ev.Usage)
	}
	return ev
}

func cloneResponse(r Response) Response {
	out := r
	if r.Message != nil {
		msgCopy := *r.Message
		msgCopy.Content = cloneContentBlocks(r.Message.Content)
		out.Message = &msgCopy
	}
	out.Usage = cloneUsage(r.Usage)
	out.Diagnostics = slices.Clone(r.Diagnostics)
	return out
}

func stripDoneEvents(q []Event) []Event {
	n := 0
	for _, ev := range q {
		if ev.Kind != EventDone {
			q[n] = ev
			n++
		}
	}
	clear(q[n:])
	return q[:n]
}

// NewStream 构造纯同步、无后台 goroutine 的单消费者拉取式 Stream。
func NewStream(ctx context.Context, hooks StreamHooks) Stream {
	if ctx == nil {
		ctx = context.Background()
	}
	return &pullStream{
		ctx:      ctx,
		hooks:    hooks,
		stepDone: hooks.Step == nil,
	}
}

func (s *pullStream) finalize(cause error) {
	if s.finalized {
		return
	}
	s.finalized = true
	if s.hooks.Build != nil {
		resp, err := s.hooks.Build(cause)
		if cause != nil && err == nil {
			err = cause
		}
		s.resp = cloneResponse(resp)
		s.err = err
		return
	}
	s.resp = Response{}
	s.err = cause
}

func (s *pullStream) recordFailure(err error) {
	s.stepDone = true
	s.stepErr = err
	s.queue = stripDoneEvents(s.queue)
	if len(s.queue) == 0 || s.queue[len(s.queue)-1].Kind != EventError {
		s.queue = append(s.queue, Event{Kind: EventError, Err: err})
	}
}

func (s *pullStream) Next() bool {
	if s == nil || s.closed {
		if s != nil {
			s.curr = Event{}
		}
		return false
	}

	for len(s.queue) == 0 && !s.stepDone {
		if ctxErr := s.ctx.Err(); ctxErr != nil {
			s.recordFailure(ctxErr)
			break
		}

		startLen := len(s.queue)
		done, stepErr := s.hooks.Step(func(ev Event) {
			s.queue = append(s.queue, cloneEvent(ev))
		})
		if s.closed {
			s.queue = nil
			s.curr = Event{}
			return false
		}
		if stepErr == nil {
			for _, ev := range s.queue[startLen:] {
				if ev.Kind == EventError && ev.Err != nil {
					stepErr = ev.Err
					break
				}
			}
		}
		if stepErr != nil {
			s.recordFailure(stepErr)
		} else if done {
			s.stepDone = true
		}
	}

	if len(s.queue) == 0 {
		if s.hooks.Step != nil && !s.finalized {
			s.finalize(s.stepErr)
			if s.err != nil {
				s.curr = Event{Kind: EventError, Err: s.err}
				return true
			}
		}
		s.curr = Event{}
		return false
	}

	ev := s.queue[0]
	s.queue = s.queue[1:]

	if (len(s.queue) == 0 && s.stepDone) || ev.Kind == EventDone || ev.Kind == EventError {
		if ev.Kind == EventDone || ev.Kind == EventError {
			s.queue = nil
			s.stepDone = true
		}
		if !s.finalized {
			s.finalize(s.stepErr)
		}
		if s.err != nil {
			switch ev.Kind {
			case EventDone:
				ev = Event{Kind: EventError, Err: s.err}
			case EventError:
				ev.Err = s.err
			default:
				s.queue = append(s.queue, Event{Kind: EventError, Err: s.err})
			}
		}
	}

	s.curr = ev
	return true
}

func (s *pullStream) Event() Event {
	if s == nil || s.closed {
		return Event{}
	}
	return cloneEvent(s.curr)
}

func (s *pullStream) Result() (Response, error) {
	if s == nil {
		return Response{}, ErrStreamClosed
	}

	s.queue = nil
	s.curr = Event{}

	if s.finalized {
		return cloneResponse(s.resp), s.err
	}
	if s.closed {
		s.finalize(ErrStreamClosed)
		return cloneResponse(s.resp), s.err
	}

	for !s.stepDone {
		if ctxErr := s.ctx.Err(); ctxErr != nil {
			s.stepDone = true
			s.stepErr = ctxErr
			break
		}
		var emittedErr error
		done, stepErr := s.hooks.Step(func(ev Event) {
			if ev.Kind == EventError && ev.Err != nil && emittedErr == nil {
				emittedErr = ev.Err
			}
		})
		if s.closed {
			s.stepDone = true
			s.finalize(ErrStreamClosed)
			return cloneResponse(s.resp), s.err
		}
		if stepErr == nil {
			stepErr = emittedErr
		}
		if stepErr != nil {
			s.stepDone = true
			s.stepErr = stepErr
			break
		}
		if done {
			s.stepDone = true
			break
		}
	}

	if !s.finalized {
		cause := s.stepErr
		if cause == nil && s.hooks.Step == nil {
			cause = s.ctx.Err()
		}
		s.finalize(cause)
	}
	return cloneResponse(s.resp), s.err
}

func (s *pullStream) Close() error {
	if s == nil || s.closed {
		return nil
	}
	s.closed = true
	s.queue = nil
	s.curr = Event{}
	if s.hooks.Close != nil {
		return s.hooks.Close()
	}
	return nil
}
