package clock

import (
	"os"
	"time"
)

type Clock interface{ Now() (time.Time, error) }

type Real struct{}

func (Real) Now() (time.Time, error) { return time.Now().UTC(), nil }

type Environment struct {
	TestClock bool
	Getenv    func(string) string
}

func (c Environment) Now() (time.Time, error) {
	if c.TestClock {
		getenv := c.Getenv
		if getenv == nil {
			getenv = os.Getenv
		}
		if value := getenv("JAX_TEST_NOW"); value != "" {
			now, err := time.Parse(time.RFC3339, value)
			return now.UTC(), err
		}
	}
	return Real{}.Now()
}
