package platform

import "sync"

// WorkQueue keeps one FIFO per key. Only the first submitter starts a consumer.
// An empty Next retires that consumer, atomically with respect to Submit.
type WorkQueue[T any] struct {
	mu      sync.Mutex
	waiting map[string][]T
}

func (q *WorkQueue[T]) Submit(key string, task T) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.waiting == nil {
		q.waiting = make(map[string][]T)
	}
	queue, active := q.waiting[key]
	q.waiting[key] = append(queue, task)
	return !active
}

func (q *WorkQueue[T]) Next(key string) (T, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	items := q.waiting[key]
	var zero T
	if len(items) == 0 {
		delete(q.waiting, key)
		return zero, false
	}
	item := items[0]
	items[0] = zero
	q.waiting[key] = items[1:]
	return item, true
}
