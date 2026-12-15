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

package configs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSessionTreeConfig_Defaults(t *testing.T) {
	var c SessionTreeConfig
	if !c.IsEnabled() {
		t.Error("SessionTree should default on")
	}
	if c.Promotion.IsEnabled() {
		t.Errorf("default Promotion.IsEnabled = true, want false")
	}
	if got := c.Promotion.PromoterKind(); got != "compressor" {
		t.Errorf("default PromoterKind = %q, want compressor", got)
	}
	if !c.Promotion.AllChildrenDoneEnabled() {
		t.Errorf("default AllChildrenDoneEnabled = false, want true")
	}
}

// TestSessionTreeConfig_PromoterKindNormalises confirms whitespace and case
// don't break the "compressor / llm / noop" switch downstream.
func TestSessionTreeConfig_PromoterKindNormalises(t *testing.T) {
	cases := map[string]string{
		"":           "compressor",
		" llm ":      "llm",
		"LLM":        "llm",
		"NoOp":       "noop",
		"compressor": "compressor",
	}
	for input, want := range cases {
		c := SessionTreePromotionConfig{Promoter: input}
		if got := c.PromoterKind(); got != want {
			t.Errorf("PromoterKind(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestSessionGoalDefaults(t *testing.T) {
	for _, key := range []string{"VV_SESSION_ENABLED", "VV_TREE_ENABLED", "VV_DISPATCHER_WRITE_TREE", "VV_AGENTS_INTERRUPT_ENABLED"} {
		t.Setenv(key, "")
	}
	for _, tc := range []struct {
		name, config                 string
		session, tree, goals, mirror bool
	}{
		{"missing", "", true, true, true, true},
		{"session off", "session: {enabled: false}", false, false, false, true},
		{"tree off", "session_tree: {enabled: false}", true, false, false, true},
		{"goals off", "session_tree: {goals: {enabled: false}}", true, true, false, true},
		{"mirror off", "orchestrate: {write_tree: false}", true, true, true, false},
		{"interrupt", "agents: {interrupt_enabled: true}", true, true, false, true},
		{"index", "session_tree: {vector_index: {enabled: true}}", true, true, false, true},
		{"explicit conflict", "agents: {interrupt_enabled: true}\nsession_tree: {goals: {enabled: true}}", true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if tc.config != "" {
				if err := os.WriteFile(path, []byte(tc.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 2; i++ {
				cfg, err := Load(path, false)
				if err != nil {
					t.Fatal(err)
				}
				if cfg.Session.IsEnabled() != tc.session || cfg.SessionTree.IsEnabled() != tc.tree || cfg.SessionTree.Goals.Enabled != tc.goals || cfg.Orchestrate.IsWriteTreeEnabled() != tc.mirror {
					t.Fatalf("load %d: session=%t tree=%t goals=%t mirror=%t", i, cfg.Session.IsEnabled(), cfg.SessionTree.IsEnabled(), cfg.SessionTree.Goals.Enabled, cfg.Orchestrate.IsWriteTreeEnabled())
				}
				if err = Save(cfg, path); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
