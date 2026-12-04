// Copyright 2024 New Vector Ltd.
// Copyright 2022 The Matrix.org Foundation C.I.C.
//
// SPDX-License-Identifier: AGPL-3.0-only OR LicenseRef-Element-Commercial
// Please see LICENSE files in the repository root for full details.

//go:build !wasm && !windows

package util

import (
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
)

func getMemoryStats(p *phoneHomeStats) error {
	oldUsage := p.prevData
	newUsage := syscall.Rusage{}
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &newUsage); err != nil {
		logrus.WithError(err).Error("unable to get usage")
		return err
	}
	newData := timestampToRUUsage{timestamp: time.Now().Unix(), usage: newUsage}
	p.prevData = newData

	usedCPUTime := cpuSeconds(newUsage) - cpuSeconds(oldUsage.usage)

	if usedCPUTime == 0 || newData.timestamp == oldUsage.timestamp {
		p.stats["cpu_average"] = 0
	} else {
		p.stats["cpu_average"] = usedCPUTime / (newData.timestamp - oldUsage.timestamp) * 100 //nolint:mnd
	}
	p.stats["memory_rss"] = newUsage.Maxrss
	return nil
}

// cpuSeconds returns the user and system CPU time in whole seconds.
// TimevalToNsec returns int64 on every platform, unlike Timeval.Sec, which is int32 on 32-bit ARM.
func cpuSeconds(usage syscall.Rusage) int64 {
	return (syscall.TimevalToNsec(usage.Utime) / int64(time.Second)) + (syscall.TimevalToNsec(usage.Stime) / int64(time.Second))
}
