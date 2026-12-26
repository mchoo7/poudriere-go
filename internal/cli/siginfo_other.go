//go:build !freebsd

package cli

import "context"

func (buildOptions) watchInfo(context.Context, string, string) func() { return func() {} }
