//go:build !linux && !darwin

package service

import "time"

func processCPUTime() (time.Duration, bool) { return 0, false }
