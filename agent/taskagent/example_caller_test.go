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

package taskagent_test

import (
	"fmt"
	"log"
	"time"

	largemodel "github.com/vogo/largemodel/model"
	"github.com/vogo/vage/agent"
	"github.com/vogo/vage/agent/taskagent"
)

// ExampleWithCaller_failover spreads one logical model over several
// OpenAI-compatible endpoints.
func ExampleWithCaller_failover() {
	caller, err := largemodel.BuildCaller(
		largemodel.OpenAIConfig{
			Strategy: largemodel.StrategyFailover,
			Endpoints: []largemodel.OpenAIEndpoint{
				{Alias: "primary", BaseURL: "https://api.openai.com/v1", APIKey: "sk-primary", Model: "gpt-4o"},
				{Alias: "backup", BaseURL: "https://backup.example.com/v1", APIKey: "sk-backup", Model: "gpt-4o-mini"},
			},
		},
		largemodel.WithRecoverTime(5*time.Minute),
		largemodel.WithConcurrency(4),
	)
	if err != nil {
		log.Fatal(err)
	}

	model := largemodel.New(caller)

	a := taskagent.New(
		agent.Config{ID: "assistant", Protocol: model.Protocol()},
		taskagent.WithCaller(model),
		taskagent.WithModel("gpt-4o"),
	)

	fmt.Println(a.Protocol())
	// Output: openai-chat
}

// ExampleWithCaller_tenantBinding maps a tenant (or credential domain) onto
// a same-protocol ComposeCaller at Agent construction. Failover stays inside
// that caller's router pool; the ReAct loop does not swap callers.
func ExampleWithCaller_tenantBinding() {
	type tenantID string

	buildForTenant := func(_ tenantID) (largemodel.ComposeCaller, error) {
		return largemodel.BuildCaller(largemodel.OpenAIConfig{
			Strategy: largemodel.StrategyFailover,
			Endpoints: []largemodel.OpenAIEndpoint{
				{Alias: "primary", BaseURL: "https://api.openai.com/v1", APIKey: "sk-primary", Model: "gpt-4o"},
				{Alias: "backup", BaseURL: "https://backup.example.com/v1", APIKey: "sk-backup", Model: "gpt-4o-mini"},
			},
		})
	}

	// Host cache: one ComposeCaller per tenant, reused across Runs.
	callers := map[tenantID]largemodel.Caller{}
	c, err := buildForTenant("acme")
	if err != nil {
		log.Fatal(err)
	}
	callers["acme"] = c

	model := largemodel.New(callers["acme"])
	a := taskagent.New(
		agent.Config{ID: "assistant", Protocol: model.Protocol()},
		taskagent.WithCaller(model),
		taskagent.WithModel("gpt-4o"),
	)

	fmt.Println(a.Protocol())
	// Output: openai-chat
}
