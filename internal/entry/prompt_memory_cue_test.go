// SPDX-License-Identifier: AGPL-3.0-or-later

package entry

import "testing"

func TestChooseLayersAttachesMemoryRulesForDurableStatement(t *testing.T) {
	cases := []struct {
		text string
		want bool
	}{
		{"我习惯用 Vim，以后代码示例都用它", true},
		{"记住：我不吃香菜", true},
		{"From now on, answer in English", true},
		{"I prefer tabs over spaces", true},
		{"帮我看一下这个函数为什么慢", false},
		{"what is the weather like", false},
		{"", false},
	}
	for _, c := range cases {
		got := ChooseLayers([]Turn{{Role: "user", Content: c.text}}).MemoryRules
		if got != c.want {
			t.Errorf("ChooseLayers(%q).MemoryRules = %v, want %v", c.text, got, c.want)
		}
	}
}

func TestChooseLayersIgnoresDurableCueInAssistantTurn(t *testing.T) {
	l := ChooseLayers([]Turn{{Role: "assistant", Content: "记住这个"}})
	if l.MemoryRules {
		t.Fatal("an assistant turn must not attach the memory rules")
	}
}

func TestMemoryRulesAskForVisibleAcknowledgement(t *testing.T) {
	if got := BuildPrompt(PromptOptions{History: []Turn{{Role: "user", Content: "记住我叫小明"}}}); !containsAll(got, "Visibility and trust", "已记住") {
		t.Fatal("memory rules should ask the model to acknowledge writes briefly")
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
