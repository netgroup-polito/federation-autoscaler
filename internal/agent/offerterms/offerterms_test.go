/*
Copyright 2026 Politecnico di Torino - NetGroup.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package offerterms

import (
	"reflect"
	"strings"
	"testing"
)

func TestOtherThroughTheCatalogExtras(t *testing.T) {
	pieces := []string{"Daily backups", " ", "We speak Italian", strings.Repeat("à", 300)}
	extra := ExtraFromOther(pieces)
	if len(extra) != 3 || extra["other-2"] != "We speak Italian" || len([]rune(extra["other-3"].(string))) != maxExtraRunes {
		t.Errorf("extra = %v", extra)
	}
	if ExtraFromOther([]string{""}) != nil {
		t.Error("nothing to say must give no extras")
	}

	extra = map[string]any{
		"other-10": "ten", "other-2": "two", "backup": "daily", "gpu-memory-gb": 24.0, "public-ip": false,
		"list": []any{"ignored"}, "other-x": "named",
	}
	want := []string{"two", "ten", "backup=daily", "gpu-memory-gb=24", "other-x=named", "public-ip=false"}
	if got := OtherFromExtra(extra); !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
