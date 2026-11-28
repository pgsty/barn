package linuxvm

import (
	"runtime"
	"sync"
	"time"
)

func DefaultParallelism() int {
	return max(1, runtime.NumCPU()-2)
}

func (m Manager) concurrency(nodes int) int {
	if m.Parallelism == nil {
		return boundedConcurrency(nodes, DefaultParallelism())
	}
	if *m.Parallelism == 0 {
		return max(1, nodes)
	}
	return boundedConcurrency(nodes, *m.Parallelism)
}

func boundedConcurrency(nodes, parallelism int) int {
	if parallelism <= 0 {
		parallelism = DefaultParallelism()
	}
	return min(max(1, nodes), parallelism)
}

// runIndexedWorkers executes work(0..count-1) across at most concurrency goroutines.
func runIndexedWorkers(count, concurrency int, work func(index int)) {
	if count <= 0 {
		return
	}
	workers := boundedConcurrency(count, concurrency)
	jobs := make(chan int)
	var wait sync.WaitGroup
	wait.Add(workers)
	for range workers {
		go func() {
			defer wait.Done()
			for index := range jobs {
				work(index)
			}
		}()
	}
	for index := range count {
		jobs <- index
	}
	close(jobs)
	wait.Wait()
}

func nowOrUTC(fn func() time.Time) time.Time {
	if fn != nil {
		return fn().UTC()
	}
	return time.Now().UTC()
}
