//go:build !linux

package golem

import "errors"

func dedicateWorkerCores(int, []int) (*workerThreads, error) {
	return nil, errors.New("CPU affinity requires Linux")
}
