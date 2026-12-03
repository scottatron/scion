// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/spf13/cobra"
)

var (
	hubGitHubConnectNoBrowser bool
	hubGitHubConnectTimeout   time.Duration
	hubGitHubPollInterval     = 2 * time.Second
	hubGitHubOpenBrowser      = util.OpenBrowser
)

var hubGitHubCmd = &cobra.Command{
	Use:   "github",
	Short: "Manage your GitHub account connection (user OAuth)",
	Long: `Connect, inspect and disconnect the GitHub account the Hub uses to run
agents with --github-token-preference=user (commits and PRs attributed to you).`,
}

var hubGitHubStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show your GitHub connection status",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, _, ctx, cancel, err := hubGitHubClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		return runHubGitHubStatus(ctx, svc, cmd.OutOrStdout())
	},
}

var hubGitHubConnectCmd = &cobra.Command{
	Use:   "connect",
	Short: "Connect your GitHub account via the browser",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, endpoint, _, _, err := hubGitHubClient(cmd)
		if err != nil {
			return err
		}
		return runHubGitHubConnect(cmd.Context(), svc, endpoint, cmd.OutOrStdout(), cmd.ErrOrStderr(), hubGitHubConnectTimeout, !hubGitHubConnectNoBrowser)
	},
}

var hubGitHubDisconnectCmd = &cobra.Command{
	Use:   "disconnect",
	Short: "Revoke and remove your GitHub connection",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		svc, _, ctx, cancel, err := hubGitHubClient(cmd)
		if err != nil {
			return err
		}
		defer cancel()
		if err := svc.Disconnect(ctx); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "GitHub disconnected.")
		return nil
	},
}

func init() {
	hubGitHubConnectCmd.Flags().BoolVar(&hubGitHubConnectNoBrowser, "no-browser", false, "Print the authorization URL instead of opening a browser")
	hubGitHubConnectCmd.Flags().DurationVar(&hubGitHubConnectTimeout, "timeout", 5*time.Minute, "How long to wait for the connection to complete")
	hubGitHubCmd.AddCommand(hubGitHubStatusCmd, hubGitHubConnectCmd, hubGitHubDisconnectCmd)
	hubCmd.AddCommand(hubGitHubCmd)
}

func hubGitHubClient(cmd *cobra.Command) (hubclient.GitHubOAuthService, string, context.Context, context.CancelFunc, error) {
	_, client, endpoint, err := requireArtifactHubClient()
	if err != nil {
		return nil, "", nil, nil, err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
	return client.GitHubOAuth(), endpoint, ctx, cancel, nil
}

func runHubGitHubStatus(ctx context.Context, svc hubclient.GitHubOAuthService, out io.Writer) error {
	st, err := svc.Status(ctx)
	if err != nil {
		return err
	}
	if !st.Configured {
		// The Hub still reports any existing grant so it is not hidden.
		_, _ = fmt.Fprintln(out, "GitHub OAuth is not configured on this Hub.")
	}
	_, _ = fmt.Fprintf(out, "Status:   %s\n", st.Status)
	if st.GitHubLogin != "" {
		_, _ = fmt.Fprintf(out, "Account:  %s\n", st.GitHubLogin)
	}
	if st.StatusReason != "" {
		_, _ = fmt.Fprintf(out, "Reason:   %s\n", st.StatusReason)
	}
	if st.AccessTokenExpiresAt != nil {
		_, _ = fmt.Fprintf(out, "Access token expires:  %s\n", st.AccessTokenExpiresAt.UTC().Format(time.RFC3339))
	}
	if st.RefreshTokenExpiresAt != nil {
		_, _ = fmt.Fprintf(out, "Refresh token expires: %s\n", st.RefreshTokenExpiresAt.UTC().Format(time.RFC3339))
	}
	if st.Configured && st.Status == "reauth_required" {
		_, _ = fmt.Fprintln(out, "Run `scion hub github connect` to reconnect.")
	}
	return nil
}

// runHubGitHubConnect sends the user to the Hub authorize URL (the browser
// carries the Hub session; the state cookie is set there) and polls status
// until the connection is established.
func runHubGitHubConnect(ctx context.Context, svc hubclient.GitHubOAuthService, endpoint string, out, errw io.Writer, timeout time.Duration, openBrowser bool) error {
	st, err := svc.Status(ctx)
	if err != nil {
		return err
	}
	if !st.Configured {
		return errors.New("GitHub OAuth is not configured on this Hub")
	}
	if st.ExperimentDisabled {
		return errors.New("GitHub user OAuth is disabled on this Hub; an admin must enable the hub.github_user_oauth experiment")
	}
	if st.Status == "revoking" {
		return errors.New("a GitHub disconnect is still in progress; wait for it to finish and retry `scion hub github connect`")
	}
	startGen := st.Generation
	if st.Connected {
		_, _ = fmt.Fprintf(out, "Already connected as %s; reconnecting.\n", st.GitHubLogin)
	}
	if endpoint == "" {
		return errors.New("hub endpoint is not known")
	}
	authURL := strings.TrimRight(endpoint, "/") + hubclient.GitHubOAuthAuthorizePath
	_, _ = fmt.Fprintf(out, "Open this URL to authorize GitHub:\n  %s\n", authURL)
	if openBrowser {
		if err := hubGitHubOpenBrowser(authURL); err != nil {
			_, _ = fmt.Fprintf(errw, "Could not open a browser: %v\n", err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(hubGitHubPollInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return errors.New("timed out waiting for GitHub authorization")
		case <-tick.C:
		}
		st, err := svc.Status(ctx)
		if err != nil {
			if isFatalGitHubPollError(err) {
				return fmt.Errorf("checking GitHub connection status: %w", err)
			}
			continue
		}
		if !st.Configured {
			return errors.New("GitHub OAuth is not configured on this Hub")
		}
		if st.Connected && st.Generation > startGen {
			_, _ = fmt.Fprintf(out, "Connected GitHub account %s.\n", st.GitHubLogin)
			return nil
		}
		if st.Status == "reauth_required" && st.Generation > startGen {
			msg := "GitHub authorization failed; the connection requires re-authorization"
			if st.StatusReason != "" {
				msg += " (" + st.StatusReason + ")"
			}
			return errors.New(msg)
		}
	}
}

// isFatalGitHubPollError reports whether a status error will not resolve by
// retrying: any 4xx API response. Network errors and 5xx are transient.
func isFatalGitHubPollError(err error) bool {
	var apiErr *apiclient.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode >= 400 && apiErr.StatusCode < 500
	}
	return false
}
