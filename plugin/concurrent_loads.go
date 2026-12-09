package plugin

import "sync"

// loadPluginsConcurrently runs every load for indexes [0, count) concurrently
// and returns the results in index order. Rust #66483 removed the eight-plugin
// buffer so a slow earlier plugin cannot delay independent later loads; the
// configured-name order still decides duplicate MCP precedence and startup hook
// warning order, which keeping the results indexed preserves.
func loadPluginsConcurrently[T any](count int, load func(index int) T) []T {
	results := make([]T, count)
	if count <= 0 {
		return results
	}
	workers := count
	var next atomicIndex
	var wg sync.WaitGroup
	wg.Add(workers)
	for worker := 0; worker < workers; worker++ {
		go func() {
			defer wg.Done()
			for {
				index, ok := next.take(count)
				if !ok {
					return
				}
				results[index] = load(index)
			}
		}()
	}
	wg.Wait()
	return results
}

// atomicIndex hands out the next work item without a channel allocation.
type atomicIndex struct {
	mu   sync.Mutex
	next int
}

func (a *atomicIndex) take(limit int) (int, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.next >= limit {
		return 0, false
	}
	index := a.next
	a.next++
	return index, true
}
