package titles

import "testing"

func TestEveryTitleIsComplete(t *testing.T) {
	for name, title := range All {
		if title.Name != name || title.Listen == "" || title.NewServer == nil {
			t.Errorf("%s: Name, Listen and NewServer are all required", name)
		}
	}
}
