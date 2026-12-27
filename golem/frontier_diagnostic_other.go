//go:build !linux

package golem

import "time"

type frontierDiagnostic struct{}

func (w *Worker) frontierThread() func()        { return func() {} }
func (w *Worker) frontierMark(int)              {}
func (w *Worker) frontierPublish(time.Duration) {}
