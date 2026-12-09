//go:build fakeshellonly

package main

import "errors"

func persistAgent(_, _, _ string) error {
	return errors.New("scomp persist is not available in the fakeshellonly build")
}
