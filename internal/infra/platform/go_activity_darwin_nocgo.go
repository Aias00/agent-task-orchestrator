//go:build darwin && !cgo

package platform

import "context"

func activityChildren(context.Context, int) (map[int][]int, bool) { return nil, false }
func activityGoCommand(int) ([]string, string, error)             { return nil, "", ErrProcessUnknown }
func processArguments(int) ([]string, error)                      { return nil, ErrProcessUnknown }
