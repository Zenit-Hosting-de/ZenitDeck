// Command zenitdeck is the ZenitDeck command line client (docs/ARCHITECTURE.md
// 2.6). It uses the panel's Connect API with a personal API token
// ("zdp_...", APITokenService) and only offers high-level operations; there
// is no generic "exec action" command.
//
// Configuration: ~/.config/zenitdeck/config.json (os.UserConfigDir), written
// by "zenitdeck login" with mode 0600 and refused when readable by group or
// others. The token is taken from ZENITDECK_TOKEN when set (preferred), else
// from the configuration file. See "zenitdeck help".
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := Run(ctx, os.Args[1:], DefaultEnv())
	stop()
	os.Exit(code)
}
