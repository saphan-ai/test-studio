package dependent

import "example.invalid/gtdselector/pkg/changed"

func Sum() int { return changed.Value() + 1 }
