// Command crush-dsh runs Charm Crush's TUI against a running DeepSeek
// Harness host instead of the in-process Crush agent.
//
// It is the ordinary Crush CLI with the dsh backend selected by default:
//
//	crush-dsh --dsh-url http://host:3080 --dsh-token <launch-token>
//
// See DSH_BACKEND.md for the design and the supported feature set.
package main

import (
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"os"

	"github.com/charmbracelet/crush/internal/cmd"
	_ "github.com/charmbracelet/crush/internal/dns"
	_ "github.com/joho/godotenv/autoload"
)

func main() {
	// Default this entry point to the harness backend; the generic
	// crush binary keeps the in-process agent as its default.
	if os.Getenv("CRUSH_BACKEND") == "" {
		_ = os.Setenv("CRUSH_BACKEND", "dsh")
	}
	if os.Getenv("CRUSH_PROFILE") != "" {
		go func() {
			slog.Info("Serving pprof at localhost:6060")
			if httpErr := http.ListenAndServe("localhost:6060", nil); httpErr != nil {
				slog.Error("Failed to pprof listen", "error", httpErr)
			}
		}()
	}
	cmd.Execute()
}
