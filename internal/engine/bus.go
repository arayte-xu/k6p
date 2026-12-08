package engine

import (
	"sync"
	"time"
)

// Event 是执行过程中推给前端的实时事件。
type Event struct {
	RunID string    `json:"runId"`
	Type  string    `json:"type"` // status | metric | insight | log | done
	At    time.Time `json:"at"`
	Data  any       `json:"data,omitempty"`
}

// 事件类型常量。
const (
	EventStatus  = "status"
	EventMetric  = "metric"
	EventInsight = "insight"
	EventLog     = "log"
	EventDone    = "done"
)

// Bus 是进程内的轻量发布订阅，用于 SSE 推送。
//
// 只做「当前进程内」的分发：控制面多副本时由各副本各自推送，
// 前端连的是处理该执行的那个副本。
type Bus struct {
	mu   sync.RWMutex
	subs map[string]map[int]chan Event
	next int
}

// NewBus 创建事件总线。
func NewBus() *Bus {
	return &Bus{subs: map[string]map[int]chan Event{}}
}

// Subscribe 订阅某次执行的事件，返回通道与取消函数。
func (b *Bus) Subscribe(runID string) (<-chan Event, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.subs[runID] == nil {
		b.subs[runID] = map[int]chan Event{}
	}
	id := b.next
	b.next++
	ch := make(chan Event, 64)
	b.subs[runID][id] = ch

	cancel := func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if m, ok := b.subs[runID]; ok {
			if c, ok := m[id]; ok {
				delete(m, id)
				close(c)
			}
			if len(m) == 0 {
				delete(b.subs, runID)
			}
		}
	}
	return ch, cancel
}

// Publish 广播事件。通道满时丢弃最旧的一条，避免慢消费者拖垮执行。
func (b *Bus) Publish(e Event) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	for _, ch := range b.subs[e.RunID] {
		select {
		case ch <- e:
		default:
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- e:
			default:
			}
		}
	}
}
