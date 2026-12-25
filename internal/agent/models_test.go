package agent

import (
	"errors"
	"strings"
	"testing"
)

func TestSelectAuthorizedModel(t *testing.T) {
	for _, test := range []struct {
		label, requested, want, code string
		available                    []string
	}{
		{label: "managed preference", available: []string{"alternate", "primary"}, want: "primary"},
		{label: "only remaining model", available: []string{"alternate"}, want: "alternate"},
		{label: "offer a choice", available: []string{"alternate", "other"}, code: "MODEL_CHOICE_REQUIRED"},
		{label: "none available", code: "MODEL_NOT_ALLOWED"},
		{label: "explicit grant", requested: "other", available: []string{"primary", "other"}, want: "other"},
		{label: "explicit denial", requested: "other", available: []string{"alternate"}, code: "MODEL_NOT_ALLOWED"},
	} {
		t.Run(test.label, func(t *testing.T) {
			chosen, err := selectAuthorizedModel("primary", test.requested, test.available)
			if test.code != "" {
				if err == nil || !strings.HasPrefix(err.Error(), test.code+":") || chosen != "" {
					t.Fatalf("got model %q and err %v, want %s", chosen, err, test.code)
				}
				if test.code == "MODEL_CHOICE_REQUIRED" && !errors.Is(err, ErrModelChoiceRequired) {
					t.Fatalf("selection menu was not requested: %v", err)
				}
			} else if err != nil || chosen != test.want {
				t.Fatalf("got model %q and err %v, want %s", chosen, err, test.want)
			}
		})
	}
}
