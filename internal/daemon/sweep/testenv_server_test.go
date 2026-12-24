package sweep_test

import "go.kenn.io/kata/internal/testenv"

func init() { testenv.NewServer = testenv.Routes() }
