package ratio_setting

// Reserved groups are opt-in. Never classify a legacy route by its price alone.
func AutoTier(group string) (GroupTier, float64, bool) {
	switch group {
	case "auto-free":
		return TierFree, 0, true
	case "auto-economy":
		return TierRelay, .2, true
	case "auto-standard":
		return TierDiscount, .8, true
	case "auto-official":
		return TierDefault, 1, true
	}
	return "", 0, false
}

func ValidAutoTier(group string, entry GroupTierEntry, ratio float64) bool {
	tier, want, ok := AutoTier(group)
	return ok && entry.Public && entry.Tier == tier && ratio == want
}
