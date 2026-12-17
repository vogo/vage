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

package tool

import (
	"context"

	"github.com/vogo/largemodel/schema"
)

// Effect describes a local handler's authority requirements. It is not part
// of the model-facing ToolDef and cannot be supplied by a remote server.
type Effect uint8

const (
	EffectUnknown Effect = iota
	EffectRead           // local inspection, including asking the user
	EffectFileEdit
	EffectBash  // bash command arguments, subject to shell classification
	EffectWrite // other state changes
	EffectProgress
	EffectDelegate
	EffectPlan
	EffectNetworkRead
	EffectSessionUpdate // checklist and memory updates outside the workspace
	EffectStateRead     // auxiliary stores outside the current goal
)

// RegisterWithEffect keeps legacy registries usable without granting them
// implicit privileges. Decorators should forward this optional operation.
func RegisterWithEffect(reg ToolRegistry, def schema.ToolDef, h ToolHandler, effect Effect) error {
	if r, ok := reg.(interface {
		RegisterWithEffect(schema.ToolDef, ToolHandler, Effect) error
	}); ok {
		return r.RegisterWithEffect(def, h, effect)
	}
	return reg.Register(def, h)
}

type (
	bindingKey struct{}
	binding    struct {
		registry *Registry
		entry    *entry
	}
)

// BindEffect pins the authorization decision to the registration seen here.
// Pass the returned context to Execute. Unsupported registries are unknown.
func BindEffect(ctx context.Context, reg ToolRegistry, name string) (context.Context, Effect) {
	if r, ok := reg.(interface {
		BindEffect(context.Context, string) (context.Context, Effect)
	}); ok {
		return r.BindEffect(ctx, name)
	}
	return ctx, EffectUnknown
}

func (r *Registry) BindEffect(ctx context.Context, name string) (context.Context, Effect) {
	r.mu.RLock()
	e := r.entries[name]
	r.mu.RUnlock()
	// Never replace a prior gate's binding when another decorator checks it.
	if b, _ := ctx.Value(bindingKey{}).(binding); b.registry == nil {
		ctx = context.WithValue(ctx, bindingKey{}, binding{r, e})
	} else if b.registry != r || b.entry != e {
		return ctx, EffectUnknown
	}
	if e == nil {
		return ctx, EffectUnknown
	}
	return ctx, e.effect
}

func localEntry(def schema.ToolDef, h ToolHandler, effect Effect) *entry {
	if h == nil || def.Source == schema.ToolSourceMCP || def.MCPServerURI != "" || effect > EffectStateRead {
		effect = EffectUnknown
	}
	return &entry{def: def, handler: h, effect: effect}
}
