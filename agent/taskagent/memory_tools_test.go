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

package taskagent

import (
	"strings"
	"testing"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/memory"
	"github.com/vogo/vage/tool"
)

func TestMemoryToolScopes(t *testing.T) {
	mgr := memory.NewManager(memory.WithSession(memory.NewSessionMemory("", "")), memory.WithStore(memory.NewInMemoryLongTermMemory()))
	a, b := tool.NewRegistry(), tool.NewRegistry()
	for id, reg := range map[string]*tool.Registry{"a": a, "b": b} {
		if err := RegisterMemoryTools(reg, id, mgr); err != nil {
			t.Fatal(err)
		}
	}
	call := func(reg *tool.Registry, sid, name, args string) string {
		t.Helper()
		res, err := reg.Execute(schema.WithSessionID(t.Context(), sid), name, args)
		if err != nil || res.IsError || len(res.Content) == 0 {
			t.Fatalf("%v %v", res, err)
		}
		return res.Content[0].Text
	}
	call(a, "one", "memory_set", `{"namespace":"project","key":"style","value":"shared-value"}`)
	private := `{"namespace":"local","key":"style","value":"private-value"}`
	call(a, "one", "memory_set", private)
	local := `{"namespace":"local"}`
	for _, tc := range []struct {
		reg             *tool.Registry
		sid, args, want string
	}{
		{a, "one", local, "private-value"},
		{a, "two", local, "no entries"},
		{b, "one", local, "no entries"},
		{a, "two", "{}", "shared-value"},
		{b, "one", "{}", "no entries"},
	} {
		got := call(tc.reg, tc.sid, "memory_recall", tc.args)
		if !strings.Contains(got, tc.want) || tc.args == "{}" && strings.Contains(got, "private-value") {
			t.Errorf("got %q want %q", got, tc.want)
		}
	}
	if res, err := a.Execute(t.Context(), "memory_set", private); err != nil || !res.IsError {
		t.Fatalf("missing session: %v %v", res, err)
	}
	call(a, "one", "memory_set", `{"namespace":"local","key":"style","op":"delete"}`)
	if got := call(a, "one", "memory_recall", local); got != "no entries" {
		t.Fatal(got)
	}
}
