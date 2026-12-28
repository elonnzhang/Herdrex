package server

import "testing"

// A Tailscale principal is named by its stable IDs. A tagged device has no
// user, so its key follows the stable node ID, which survives a rename; two
// devices with different stable IDs stay separate even when their display or
// node name is the same.
func TestPrincipalKeyStableNodeID(t *testing.T) {
	device := func(display, node, nodeID, login string, tags []string, uid any) map[string]any {
		p := map[string]any{
			"kind":       "tailscale",
			"transport":  "tailscale",
			"display":    display,
			"node":       node,
			"login_name": login,
		}
		if nodeID != "" {
			p["node_id"] = nodeID
		}
		if tags != nil {
			p["tags"] = tags
		}
		if uid != nil {
			p["user_id"] = uid
		}
		return p
	}

	before := device("tagged-devices", "ci-1", "nCI1", "", []string{"tag:ci"}, nil)
	after := device("tagged-devices", "ci-2", "nCI1", "", []string{"tag:ci"}, nil)
	if got := principalKey(before); got != "tailscale|node:nCI1" {
		t.Fatalf("principalKey(before) = %q; want tailscale|node:nCI1", got)
	}
	if principalKey(before) != principalKey(after) {
		t.Errorf("renaming a node changed its principal key: %q vs %q", principalKey(before), principalKey(after))
	}

	other := device("tagged-devices", "ci-1", "nCI2", "", []string{"tag:ci"}, nil)
	if principalKey(before) == principalKey(other) {
		t.Errorf("two nodes with different stable IDs share principal key %q", principalKey(before))
	}

	// Without a stable node ID the node name is all there is.
	named := device("tagged-devices", "ci-3", "", "", []string{"tag:ci"}, nil)
	if got := principalKey(named); got != "tailscale|node:ci-3" {
		t.Errorf("principalKey(named) = %q; want tailscale|node:ci-3", got)
	}

	// A tagged device is a machine. An owning user ID must not merge two
	// tagged devices into one principal.
	owned1 := device("tagged-devices", "ci-1", "nCI1", "", []string{"tag:ci"}, "100")
	owned2 := device("tagged-devices", "ci-2", "nCI2", "", []string{"tag:ci"}, "100")
	if principalKey(owned1) == principalKey(owned2) {
		t.Errorf("two tagged devices of one user share principal key %q", principalKey(owned1))
	}

	// A person's devices are still named by the user ID, not by the node.
	laptop := device("alice@example.com", "laptop", "nLaptop", "alice@example.com", nil, "100")
	phone := device("alice@example.com", "phone", "nPhone", "alice@example.com", nil, "100")
	if got := principalKey(laptop); got != "tailscale|user:100" {
		t.Errorf("principalKey(laptop) = %q; want tailscale|user:100", got)
	}
	if principalKey(laptop) != principalKey(phone) {
		t.Error("one user's two devices do not share a principal key")
	}
}
