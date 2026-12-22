package qualification

// Evaluate judges one qualification worker result against a check sample
// with the same rules as plan --test: reference equals the known score, the
// empty submission and an optional wrong sample score strictly below it and
// replay reproduces it. Sample keys: score, empty_score, wrong_score and
// wrong (present when a wrong sample was scored).
func Evaluate(raw map[string]any, folder, id, side string, sample map[string]any) (map[string]any, error) {
	return evaluate(raw, folder, id, side, sample)
}
