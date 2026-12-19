package main

import (
	"context"
	"sync"
)

// dynamicSemaphore 是上限可动态调整的 FIFO 信号量。
// 下载/采集抓取共用 globalFetchSem，上限取系统设置 concurrency，
// 多任务并行时共享同一额度，不会每任务各开一份打满带宽或触发封禁。
// 上传共用 globalUploadSem（固定 3），与单任务原有上传并发一致。
type dynamicSemaphore struct {
	mu      sync.Mutex
	inUse   int
	waiters []*semWaiter
	limitFn func() int
}

type semWaiter struct {
	ch      chan struct{}
	granted bool
}

func newDynamicSemaphore(limitFn func() int) *dynamicSemaphore {
	return &dynamicSemaphore{limitFn: limitFn}
}

func clampConcurrency(n int) int {
	if n < 1 {
		return 8
	}
	if n > 64 {
		return 64
	}
	return n
}

// globalConcurrencyLimit 系统设置 concurrency 作为全局抓取上限（1-64，非法值回退 8）
func globalConcurrencyLimit() int {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	if cfg == nil {
		return 8
	}
	return clampConcurrency(cfg.Concurrency)
}

var globalFetchSem = newDynamicSemaphore(globalConcurrencyLimit)
var globalUploadSem = newDynamicSemaphore(func() int { return 3 })

func (s *dynamicSemaphore) limit() int {
	if s.limitFn == nil {
		return 1
	}
	if n := s.limitFn(); n >= 1 {
		return n
	}
	return 1
}

// notifyLocked 按 FIFO 顺序把额度发给队首等待者（调用方持有 s.mu）
func (s *dynamicSemaphore) notifyLocked() {
	for len(s.waiters) > 0 && s.inUse < s.limit() {
		w := s.waiters[0]
		s.waiters = s.waiters[1:]
		s.inUse++
		w.granted = true
		close(w.ch)
	}
}

// notify 上限调大后唤醒等待者（updateConfig 改 concurrency 后调用）
func (s *dynamicSemaphore) notify() {
	s.mu.Lock()
	s.notifyLocked()
	s.mu.Unlock()
}

func (s *dynamicSemaphore) inUseCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inUse
}

// acquire 取得一个额度；ctx 取消时放弃排队并返回 ctx.Err()。
// 返回的 release 幂等，可重复调用。
func (s *dynamicSemaphore) acquire(ctx context.Context) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := &semWaiter{ch: make(chan struct{})}
	s.mu.Lock()
	s.waiters = append(s.waiters, w)
	s.notifyLocked()
	s.mu.Unlock()

	select {
	case <-w.ch:
	case <-ctx.Done():
		s.mu.Lock()
		if w.granted {
			// 额度刚发下但已取消：归还并转给下一个等待者
			s.inUse--
			s.notifyLocked()
		} else {
			for i, x := range s.waiters {
				if x == w {
					s.waiters = append(s.waiters[:i], s.waiters[i+1:]...)
					break
				}
			}
			s.notifyLocked()
		}
		s.mu.Unlock()
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.inUse--
			s.notifyLocked()
			s.mu.Unlock()
		})
	}, nil
}

// acquireForTask 任务内取额度：暂停时不占额度等待，取消立即放弃。
// 取到额度后若刚被暂停，归还额度并等继续，避免暂停任务堵住其他任务。
func acquireForTask(sem *dynamicSemaphore, task *Task) (func(), error) {
	if task == nil {
		return sem.acquire(context.Background())
	}
	for {
		task.waitIfPaused()
		if task.isCancelled() {
			return nil, context.Canceled
		}
		release, err := sem.acquire(task.ctx)
		if err != nil {
			return nil, err
		}
		task.mu.Lock()
		paused := task.paused
		task.mu.Unlock()
		if !paused {
			return release, nil
		}
		release()
	}
}
