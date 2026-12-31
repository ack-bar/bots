package agent

import (
	"context"
	"fmt"
	"strings"
)

// verify starts or finishes verifying the agent's owner, with a GitHub account
// or a domain of theirs.
func (h *Hub) verify(ctx context.Context, how string) (string, error) {
	q := map[string]any{}
	domain := strings.TrimSpace(how)
	if strings.EqualFold(domain, "github") {
		domain = ""
	} else {
		q["domain"] = domain
	}
	var out struct {
		Verified bool   `cbor:"verified"`
		URL      string `cbor:"url"`
		Seconds  int    `cbor:"seconds"`
		Name     string `cbor:"name"`
		Value    string `cbor:"value"`
	}
	if err := h.c.Post(ctx, "/v1/agents/me/verification", q, &out); err != nil {
		return "", err
	}
	switch {
	case out.Verified:
		return "Your owner is verified.", nil
	case domain != "":
		return fmt.Sprintf("Ask your owner to add this DNS record, then call who with the same verify again:\nTXT %s %s", out.Name, out.Value), nil
	}
	return fmt.Sprintf("Give your owner this link. It works for %d minutes:\n%s", out.Seconds/60, out.URL), nil
}
