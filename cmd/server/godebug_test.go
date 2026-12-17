// Copyright 2024-2026 Solace Corporation. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"runtime/debug"
	"slices"
	"strings"
	"testing"
)

// TestSSLCertFileDoesNotReplaceSystemRoots guards the //go:debug directive in
// main.go. Losing it changes TLS trust only on macOS and Windows, which the
// Linux CI tests cannot observe, so this checks the setting built into the
// binary instead.
func TestSSLCertFileDoesNotReplaceSystemRoots(t *testing.T) {
	const want = "x509sslcertoverrideplatform=0"

	info, ok := debug.ReadBuildInfo()
	if !ok {
		t.Fatal("no build info in the test binary")
	}
	for _, s := range info.Settings {
		if s.Key == "DefaultGODEBUG" && slices.Contains(strings.Split(s.Value, ","), want) {
			return
		}
	}
	t.Errorf("DefaultGODEBUG does not contain %q; is the //go:debug directive still in main.go?", want)
}
