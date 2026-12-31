Fixture for the go-test-diff catalogue action record.

The tip checkout introduces one new red (`TestSubtractFails`) over the base
checkout, so the record expects `findings` (exit 1). The base and tip are
run as separate checkouts: `go-test-diff -base-dir <root>/base -tip-dir <root>/tip`.
