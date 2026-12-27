package contract

// MergePatch applies a JSON merge patch (RFC 7396).
func MergePatch(target, patch map[string]any) map[string]any {
	if target == nil {
		target = map[string]any{}
	}
	for key, value := range patch {
		switch value := value.(type) {
		case nil:
			delete(target, key)
		case map[string]any:
			child, _ := target[key].(map[string]any)
			target[key] = MergePatch(child, value)
		default:
			target[key] = value
		}
	}
	return target
}
