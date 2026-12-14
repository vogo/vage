/*
 * Licensed to the Apache Software Foundation (ASF) under one or more
 * contributor license agreements.  See the NOTICE file distributed with
 * this work for additional information regarding copyright ownership.
 * The ASF licenses this file to You under the Apache License, Version 2.0
 * (the "License"); you may not use this file except in compliance with
 * the License.  You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package orchestrate

import (
	"time"
)

// BackpressureConfig configures adaptive concurrency control.
type BackpressureConfig struct {
	InitialConcurrency int           // Starting concurrency level.
	MinConcurrency     int           // Minimum concurrency level.
	MaxConcurrency     int           // Maximum concurrency level.
	LatencyThreshold   time.Duration // Latency above this triggers concurrency decrease.
	AdjustInterval     time.Duration // How often to adjust concurrency.
}

// backpressureController implements adaptive concurrency control using AIMD
// (Additive Increase, Multiplicative Decrease).
type backpressureController struct {
	cfg            BackpressureConfig
	concurrency    int
	total          time.Duration
	samples        int
	lastAdjustTime time.Time
}

func newBackpressureController(cfg *BackpressureConfig) *backpressureController {
	c := *cfg
	if c.InitialConcurrency <= 0 {
		c.InitialConcurrency = 1
	}
	if c.MinConcurrency <= 0 {
		c.MinConcurrency = 1
	}
	if c.MaxConcurrency <= 0 {
		c.MaxConcurrency = c.InitialConcurrency * 4
	}
	if c.InitialConcurrency < c.MinConcurrency {
		c.InitialConcurrency = c.MinConcurrency
	}
	if c.InitialConcurrency > c.MaxConcurrency {
		c.InitialConcurrency = c.MaxConcurrency
	}
	if c.AdjustInterval <= 0 {
		c.AdjustInterval = time.Second
	}

	return &backpressureController{
		cfg:            c,
		concurrency:    c.InitialConcurrency,
		lastAdjustTime: time.Now(),
	}
}

// observe is called by the scheduler before admitting more work.
func (bp *backpressureController) observe(latency time.Duration) {
	bp.total += latency
	bp.samples++
	if time.Since(bp.lastAdjustTime) < bp.cfg.AdjustInterval {
		return
	}
	avgLatency := bp.total / time.Duration(bp.samples)
	bp.total, bp.samples = 0, 0
	bp.lastAdjustTime = time.Now()
	if avgLatency > bp.cfg.LatencyThreshold {
		// Multiplicative decrease: halve concurrency.
		bp.concurrency = max(bp.concurrency/2, bp.cfg.MinConcurrency)
	} else {
		// Additive increase: add 1.
		bp.concurrency = min(bp.concurrency+1, bp.cfg.MaxConcurrency)
	}
}

// currentConcurrency returns the current concurrency limit.
func (bp *backpressureController) currentConcurrency() int {
	return bp.concurrency
}
