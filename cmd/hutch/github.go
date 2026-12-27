package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/hashicorp/yamux"
	"github.com/spf13/cobra"

	"github.com/mouizahmed/hutch/internal/api"
)

func githubCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "github",
		Short:   "Manage the GitHub accounts your environments use",
		GroupID: "setup",
		Long: `Manage the GitHub accounts your environments use.

Each account is known by its GitHub username, and holds a login and the name and
email its commits carry. An environment is linked to one account (hutch env
github), and its boxes clone, push, run gh and commit as that account. Boxes
without an environment use the main account, starred in the list.`,
	}

	var lsJSON bool
	ls := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List GitHub accounts; * marks the main one",
		Args:    cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			var res api.GitHubAccounts
			if err := v1Do(ctx, sess, http.MethodGet, "/v1/github/accounts", nil, &res); err != nil {
				return err
			}
			if lsJSON {
				return writeJSON(os.Stdout, res)
			}
			if len(res.Accounts) == 0 {
				fmt.Println("No GitHub accounts. Sign in to one with hutch login gh.")
				return nil
			}
			return writeTable("\tACCOUNT\tCOMMITS AS\tSIGNED IN", func(w io.Writer) {
				for _, a := range res.Accounts {
					star := ""
					if a.Main {
						star = "*"
					}
					fmt.Fprintf(w, "%s\t%s\t%s <%s>\t%s\n", star, a.Login, a.GitName, a.GitEmail, ago(a.Updated))
				}
			})
		}),
	}
	ls.Flags().BoolVar(&lsJSON, "json", false, "print as JSON")

	var tokenStdin bool
	login := &cobra.Command{
		Use:   "login",
		Short: "Sign in to a GitHub account, or replace its login (same as hutch login gh)",
		Long: `Sign in to a GitHub account, or replace its login (same as hutch login gh).

It opens GitHub's own sign-in, so sign in there as the account you want first.
Environments without an account are linked to this one if it can push to them.`,
		Args: cobra.NoArgs,
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, _ []string) error {
			ensureGitIdentity(ctx, sess)
			if !tokenStdin {
				return runOAuth(ctx, sess, "/v1/github/oauth", nil, "gh")
			}
			token, err := readSecretInput(ctx, "", true)
			if err != nil {
				return err
			}
			return addGitHubToken(ctx, sess, token)
		}),
	}
	login.Flags().BoolVar(&tokenStdin, "token-stdin", false, "read a GitHub token from stdin instead of signing in with a code")

	var gitName, gitEmail string
	var set *cobra.Command
	set = &cobra.Command{
		Use:   "set <account>",
		Short: "Set the name and email of an account's commits",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			change := map[string]string{}
			if set.Flags().Changed("git-name") {
				change["git_name"] = gitName
			}
			if set.Flags().Changed("git-email") {
				change["git_email"] = gitEmail
			}
			if len(change) == 0 {
				return errors.New("nothing to set: pass --git-name or --git-email")
			}
			return v1Do(ctx, sess, http.MethodPatch, v1Path("github", "accounts", args[0]), change, nil)
		}),
	}
	set.Flags().StringVar(&gitName, "git-name", "", "author name of commits in its boxes")
	set.Flags().StringVar(&gitEmail, "git-email", "", "author email of commits in its boxes")

	main := &cobra.Command{
		Use:   "main <account>",
		Short: "Make an account the main one, which boxes without an environment use",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			var res api.GitHubAccounts
			if err := v1Do(ctx, sess, http.MethodPost, v1Path("github", "accounts", args[0], "main"), nil, &res); err != nil {
				return err
			}
			fmt.Printf("%s is the main GitHub account.\n", res.Main)
			return nil
		}),
	}

	rm := &cobra.Command{
		Use:   "rm <account>",
		Short: "Sign out of a GitHub account",
		Long:  "Sign out of a GitHub account. One that environments use can't be removed, nor the main one while there are others.",
		Args:  cobra.ExactArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if err := v1Do(ctx, sess, http.MethodDelete, v1Path("github", "accounts", args[0]), nil, nil); err != nil {
				return err
			}
			fmt.Printf("Signed out of the GitHub account %s.\n", args[0])
			return nil
		}),
	}
	cmd.AddCommand(ls, login, set, main, rm)
	return cmd
}

// addGitHubToken signs in to the account a token belongs to.
func addGitHubToken(ctx context.Context, sess *yamux.Session, token string) error {
	var in api.GitHubSignIn
	if err := v1Do(ctx, sess, http.MethodPost, "/v1/github/accounts", map[string]string{"token": token}, &in); err != nil {
		return err
	}
	printGitHubSignIn(in.Login, in.Linked)
	return nil
}

func printGitHubSignIn(login string, linked []string) {
	fmt.Printf("Signed in to the GitHub account %s; boxes receive a placeholder only.\n", login)
	if len(linked) > 0 {
		fmt.Printf("Linked to it: %s\n", strings.Join(linked, ", "))
	}
}

// environmentGitHubCommand shows, sets or clears the GitHub account an environment's
// boxes use.
func environmentGitHubCommand() *cobra.Command {
	var ref string
	var unset bool
	cmd := &cobra.Command{
		Use:   "github [<account>]",
		Short: "Show or set the GitHub account an environment's boxes use (default: this repository)",
		Long: "Show or set the GitHub account an environment's boxes use (default: this repository).\n\n" +
			"They clone, push, run gh and commit as that account. Running boxes switch at once, and\n" +
			"sleeping ones when they wake. --unset leaves the environment without one.",
		Args: cobra.MaximumNArgs(1),
		RunE: withServer(func(ctx context.Context, sess *yamux.Session, args []string) error {
			if unset && len(args) > 0 {
				return errors.New("pass an account or --unset, not both")
			}
			if len(args) == 1 && strings.TrimSpace(args[0]) == "" {
				return errors.New("the account is empty; --unset leaves the environment without one")
			}
			p, err := environmentFor(ctx, sess, ref)
			if err != nil {
				return err
			}
			if unset || len(args) == 1 {
				if p, err = setOnEnvironment(ctx, sess, p.ID, "github", strings.Join(args, "")); err != nil {
					return err
				}
			}
			if p.GitHub == "" {
				fmt.Println(p.Slug, "has no GitHub account")
			} else {
				fmt.Println(p.Slug, "uses the GitHub account", p.GitHub)
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&ref, "env", "", "environment ID or slug (default: this repository)")
	cmd.Flags().BoolVar(&unset, "unset", false, "leave the environment without a GitHub account")
	return cmd
}
