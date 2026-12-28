//go:build !linux

package main

type turnSample struct{}

func sampleTurn(pid int, scope string, prev *turnSample) (*turnSample, *TurnResources) {
	return nil, nil
}
