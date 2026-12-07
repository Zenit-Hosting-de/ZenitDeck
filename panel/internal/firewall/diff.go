package firewall

// RulesetDiff is the difference between two canonical rulesets. Rules are
// compared as a whole, including id and comment.
type RulesetDiff struct {
	Added                []Rule `json:"added,omitempty"`
	Removed              []Rule `json:"removed,omitempty"`
	InputPolicyChanged   bool   `json:"input_policy_changed,omitempty"`
	ForwardPolicyChanged bool   `json:"forward_policy_changed,omitempty"`
	// Reordered: the rules both rulesets have are in a different order.
	Reordered bool `json:"reordered,omitempty"`
	Unchanged bool `json:"unchanged"`
}

// Diff compares old and new. A nil old means "no managed ruleset": every rule
// is added and the policies count as changed.
func Diff(old *Ruleset, next Ruleset) RulesetDiff {
	var d RulesetDiff
	if old == nil {
		d.Added = append([]Rule(nil), next.Rules...)
		d.InputPolicyChanged = true
		d.ForwardPolicyChanged = next.ForwardPolicy != PolicyUnchanged
		d.Unchanged = false
		return d
	}
	d.InputPolicyChanged = old.InputPolicy != next.InputPolicy
	d.ForwardPolicyChanged = old.ForwardPolicy != next.ForwardPolicy
	oldKeys := make(map[string]int, len(old.Rules))
	for _, r := range old.Rules {
		oldKeys[r.fullKey()]++
	}
	newKeys := make(map[string]int, len(next.Rules))
	for _, r := range next.Rules {
		newKeys[r.fullKey()]++
	}
	var commonOld, commonNew []string
	for _, r := range old.Rules {
		k := r.fullKey()
		if newKeys[k] > 0 {
			commonOld = append(commonOld, k)
		} else {
			d.Removed = append(d.Removed, r)
		}
	}
	for _, r := range next.Rules {
		k := r.fullKey()
		if oldKeys[k] > 0 {
			commonNew = append(commonNew, k)
		} else {
			d.Added = append(d.Added, r)
		}
	}
	for i := range commonOld {
		if i >= len(commonNew) || commonOld[i] != commonNew[i] {
			d.Reordered = true
			break
		}
	}
	d.Unchanged = len(d.Added) == 0 && len(d.Removed) == 0 && !d.InputPolicyChanged && !d.ForwardPolicyChanged && !d.Reordered
	return d
}
