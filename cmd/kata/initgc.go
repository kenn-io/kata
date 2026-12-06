package main

// Importing cmd/kata/internal/initgc keeps its init height at
// height(runtime/debug)+1 so GC pauses before heavier third-party and internal
// packages initialize. FinishInit arms the soft initial ceiling right before
// main starts.
import "go.kenn.io/kata/cmd/kata/internal/initgc"

func init() {
	initgc.FinishInit()
}
