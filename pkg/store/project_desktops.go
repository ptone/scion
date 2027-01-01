// Copyright 2027 Google LLC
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

package store

import "strings"

// ProjectLabelDesktops is the reserved project label holding the project's
// Desktops opt-in. It is a per-project setting, not a portable or generically
// editable label: UpdateProject preserves the stored value and only
// SetProjectDesktopsOptIn changes it.
const ProjectLabelDesktops = "scion.dev/desktops"

// ProjectDesktopsOptedIn reports whether labels opt the project in to Desktops.
func ProjectDesktopsOptedIn(labels map[string]string) bool {
	return strings.EqualFold(labels[ProjectLabelDesktops], "true")
}
