import sys
sys.path.insert(0, "update/_work")
from patchlib import replace_once

path = "turn/late_steer_recheck_like_rust_test.go"

replace_once(path,
"""	if len(agent.requests) != 2 {
		t.Fatalf("requests = %d, want the opening request and one continuation", len(agent.requests))
	}""",
"""	if len(agent.requests) != 2 {
		t.Fatalf("requests = %d, want the opening request and one continuation", len(agent.requests))
	}
	if result.Iterations != 2 {
		t.Fatalf("iterations = %d, want the abandoned attempt not to consume one", result.Iterations)
	}""")
print("done")
