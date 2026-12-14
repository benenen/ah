package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func (a *app) forwardBrowserCommand() *cobra.Command {
	var browser string
	cmd := &cobra.Command{
		Use:   "browser NAME URL",
		Short: "Open an isolated Chrome window through a temporary SSH SOCKS5 proxy",
		Long: "Open an HTTP or HTTPS URL in a temporary Chrome or Chromium profile. " +
			"Keep ah running until the browser exits. Ctrl+C closes the browser and tunnel. " +
			"This temporary proxy is not saved in forward ls.",
		Example:           "  ah f browser dev https://app.internal/",
		Args:              cobra.ExactArgs(2),
		ValidArgsFunction: a.completeNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			u, err := url.Parse(args[1])
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || strings.Contains(args[1], "\\") {
				return errors.New("expected an HTTP or HTTPS URL with a host and no embedded credentials")
			}
			path, err := findBrowser(browser)
			if err != nil {
				return err
			}
			return a.browseForward(cmd, args[0], path, args[1])
		},
	}
	cmd.Flags().StringVar(&browser, "browser", "", "Chrome or Chromium executable (default: auto-detect)")
	return cmd
}

func findBrowser(override string) (string, error) {
	if override != "" {
		return exec.LookPath(override)
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome",
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium"} {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", errors.New("Chrome or Chromium not found; specify its executable with --browser")
}

func (a *app) browseForward(cmd *cobra.Command, name, path, page string) (err error) {
	conn, err := a.connection(name)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	opts := a.connectionSSHOptions(cmd, name, conn, true)
	if !cmd.Flags().Changed("keepalive") && opts.KeepAlive == 0 {
		opts.KeepAlive = 30 * time.Second
	}
	client, err := a.dialSSH(ctx, cmd, name, conn, opts, true)
	if err != nil {
		return err
	}
	defer client.Close()
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	profile, err := os.MkdirTemp("", "ah-browser-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(profile)) }()
	browser := exec.CommandContext(ctx, path,
		"--user-data-dir="+profile,
		"--proxy-server=socks5://"+listener.Addr().String(),
		"--proxy-bypass-list=<-loopback>",
		"--no-first-run", "--no-default-browser-check", "--disable-background-mode",
		"--new-window", page)
	if err = browser.Start(); err != nil {
		return fmt.Errorf("start browser: %w", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- browser.Wait()
		cancel()
	}()
	proxyErr := client.ForwardDynamic(ctx, listener, nil)
	cancel()
	browserErr := <-done
	if err := cmd.Context().Err(); err != nil {
		return err
	}
	if proxyErr != nil && !errors.Is(proxyErr, context.Canceled) {
		return proxyErr
	}
	if browserErr != nil {
		return fmt.Errorf("browser exited: %w", browserErr)
	}
	return nil
}
