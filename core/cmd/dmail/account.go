package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/oauth2"
	"golang.org/x/term"

	"github.com/arqueon/dux-mail/core/config"
	"github.com/arqueon/dux-mail/core/ent"
	entaccount "github.com/arqueon/dux-mail/core/ent/account"
	"github.com/arqueon/dux-mail/core/internal/accounts"
	"github.com/arqueon/dux-mail/core/internal/i18n"
	"github.com/arqueon/dux-mail/core/internal/keyring"
	"github.com/arqueon/dux-mail/core/internal/oauth"
	"github.com/arqueon/dux-mail/core/internal/paths"
	"github.com/arqueon/dux-mail/core/repo"
)

// accountCmd manages accounts directly against the database + keyring.
// The daemon picks changes up via system.reload (sent automatically when
// it is running). SQLite in WAL mode tolerates this second writer.
func accountCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "account", Short: "Manage mail accounts"}

	addGmail := &cobra.Command{
		Use:   "add-gmail",
		Short: "Add a Gmail account (opens the browser for OAuth consent; the address is read from the authorized profile)",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, args []string) error {
			jsonPath, _ := c.Flags().GetString("client-json")
			return runAccountAddGmail(jsonPath)
		},
	}
	addGmail.Flags().String("client-json", "", "path to the client_secret_*.json downloaded from Google Console")

	addMicrosoft := &cobra.Command{
		Use:   "add-microsoft",
		Short: "Add an Outlook.com / Microsoft 365 account (opens the browser for OAuth consent; the address is read from the authorized profile)",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, args []string) error {
			clientID, _ := c.Flags().GetString("client-id")
			return runAccountAddMicrosoft(clientID)
		},
	}
	addMicrosoft.Flags().String("client-id", "", "Application (client) ID of your Azure app registration (public client)")

	list := &cobra.Command{
		Use:   "list",
		Short: "List configured accounts",
		RunE: func(c *cobra.Command, args []string) error {
			return withDB(func(ctx context.Context, db *ent.Client) error {
				accounts, err := repo.New(db).Accounts(ctx)
				if err != nil {
					return err
				}
				for _, a := range accounts {
					fmt.Printf("%s  %-6s %-30s %s\n", a.ID, a.Type, a.Email, a.Status)
				}
				return nil
			})
		},
	}

	remove := &cobra.Command{
		Use:   "remove <account-id>",
		Short: "Remove an account (local cache + keyring secrets; the remote mailbox is untouched)",
		Args:  cobra.ExactArgs(1),
		RunE:  func(c *cobra.Command, args []string) error { return runAccountRemove(args[0]) },
	}

	reauth := &cobra.Command{
		Use:   "reauth <account-id>",
		Short: "Re-run the OAuth consent for an account",
		Args:  cobra.ExactArgs(1),
		RunE:  func(c *cobra.Command, args []string) error { return runAccountReauth(args[0]) },
	}

	addIMAP := &cobra.Command{
		Use:   "add-imap <email>",
		Short: "Add a generic IMAP account (password read from stdin; connection tested before saving)",
		Args:  cobra.ExactArgs(1),
		RunE:  func(c *cobra.Command, args []string) error { return runAccountAddIMAP(c, args[0]) },
	}
	addIMAP.Flags().String("preset", "", "provider preset: icloud|outlook|yahoo|fastmail|proton")
	addIMAP.Flags().String("host", "", "IMAP host (overrides preset)")
	addIMAP.Flags().Int("port", 0, "IMAP port (default 993)")
	addIMAP.Flags().String("security", "", "tls|starttls (default tls)")
	addIMAP.Flags().String("username", "", "login user if different from the email")
	addIMAP.Flags().String("smtp-host", "", "SMTP host for sending")
	addIMAP.Flags().Int("smtp-port", 0, "SMTP port (default 587)")
	addIMAP.Flags().String("webmail", "", "webmail URL for deep links")

	addJMAP := &cobra.Command{
		Use:   "add-jmap <email>",
		Short: "Add a JMAP account such as Stalwart or Fastmail (credentials read from stdin; connection tested before saving)",
		Args:  cobra.ExactArgs(1),
		RunE:  func(c *cobra.Command, args []string) error { return runAccountAddJMAP(c, args[0]) },
	}
	addJMAP.Flags().String("preset", "", "provider preset: stalwart|fastmail|custom")
	addJMAP.Flags().String("server", "", "JMAP server URL or session endpoint (e.g. https://mail.example.com)")
	addJMAP.Flags().String("auth", "", "authentication method: basic|bearer|oauth (default basic)")
	addJMAP.Flags().String("username", "", "login username for Basic auth if different from the email")
	addJMAP.Flags().String("account-id", "", "optional JMAP accountId override (auto-discovered by default)")
	addJMAP.Flags().String("webmail", "", "optional webmail URL for browser links")
	addJMAP.Flags().Bool("secret-stdin", false, "read the password or bearer token from stdin without a TTY prompt")
	addJMAP.Flags().String("client-id", "", "OAuth 2.0 / OIDC client ID (for --auth oauth)")
	addJMAP.Flags().String("client-secret", "", "optional OAuth 2.0 / OIDC client secret (for --auth oauth)")
	addJMAP.Flags().StringSlice("oauth-scope", nil, "optional OAuth scopes (defaults to server discovery)")
	addJMAP.Flags().String("push-transport", "", "push transport: auto|eventsource|websocket (default auto)")
	addJMAP.Flags().String("ca-cert", "", "optional PEM CA certificate path to trust for private-LAN TLS servers")
	addJMAP.Flags().Int("sync-limit", 0, "optional initial per-mailbox thread sync limit (default 200)")
	addJMAP.Flags().String("inbox-mailbox", "", "optional JMAP mailboxId override for Inbox")
	addJMAP.Flags().String("archive-mailbox", "", "optional JMAP mailboxId override for Archive")
	addJMAP.Flags().String("trash-mailbox", "", "optional JMAP mailboxId override for Trash")
	addJMAP.Flags().String("junk-mailbox", "", "optional JMAP mailboxId override for Junk/Spam")
	addJMAP.Flags().String("sent-mailbox", "", "optional JMAP mailboxId override for Sent")
	addJMAP.Flags().String("drafts-mailbox", "", "optional JMAP mailboxId override for Drafts")

	// dcal-parity subcommand groups: `dmail account setup google|microsoft`
	// and `dmail account add google|microsoft|imap|jmap`.
	setup := &cobra.Command{
		Use:   "setup",
		Short: "Store reusable OAuth desktop client credentials",
	}
	setupGoogle := &cobra.Command{
		Use:     "google",
		Aliases: []string{"gmail"},
		Short:   "Save a reusable Google OAuth desktop client (from client_secret_*.json, stdin, or flags)",
		Args:    cobra.NoArgs,
		RunE:    runAccountSetupGoogle,
	}
	setupGoogle.Flags().String("client-json", "", "path to client_secret_*.json downloaded from Google Console")
	setupGoogle.Flags().Bool("stdin-json", false, "read client JSON from standard input")
	setupGoogle.Flags().String("client-id", "", "OAuth desktop client ID")
	setupGoogle.Flags().String("client-secret", "", "OAuth desktop client secret")

	setupMicrosoft := &cobra.Command{
		Use:   "microsoft",
		Short: "Save a reusable Microsoft Azure public-client Application ID",
		Args:  cobra.NoArgs,
		RunE:  runAccountSetupMicrosoft,
	}
	setupMicrosoft.Flags().String("client-id", "", "Application (client) ID of your Azure public-client registration")
	setup.AddCommand(setupGoogle, setupMicrosoft)

	addGroup := &cobra.Command{
		Use:   "add",
		Short: "Add a mail account (google, microsoft, imap, or jmap)",
	}
	addGroupGoogle := &cobra.Command{
		Use:     "google",
		Aliases: []string{"gmail"},
		Short:   addGmail.Short,
		Args:    cobra.NoArgs,
		RunE: func(c *cobra.Command, args []string) error {
			jsonPath, _ := c.Flags().GetString("client-json")
			return runAccountAddGmail(jsonPath)
		},
	}
	addGroupGoogle.Flags().String("client-json", "", "optional path to client_secret_*.json (uses saved default when omitted)")

	addGroupMicrosoft := &cobra.Command{
		Use:   "microsoft",
		Short: addMicrosoft.Short,
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, args []string) error {
			clientID, _ := c.Flags().GetString("client-id")
			return runAccountAddMicrosoft(clientID)
		},
	}
	addGroupMicrosoft.Flags().String("client-id", "", "optional Azure Application (client) ID (uses saved default when omitted)")

	addGroupIMAP := &cobra.Command{
		Use:   "imap <email>",
		Short: addIMAP.Short,
		Args:  cobra.ExactArgs(1),
		RunE:  func(c *cobra.Command, args []string) error { return runAccountAddIMAP(c, args[0]) },
	}
	addGroupIMAP.Flags().AddFlagSet(addIMAP.Flags())

	addGroupJMAP := &cobra.Command{
		Use:   "jmap <email>",
		Short: addJMAP.Short,
		Args:  cobra.ExactArgs(1),
		RunE:  func(c *cobra.Command, args []string) error { return runAccountAddJMAP(c, args[0]) },
	}
	addGroupJMAP.Flags().AddFlagSet(addJMAP.Flags())

	addGroup.AddCommand(addGroupGoogle, addGroupMicrosoft, addGroupIMAP, addGroupJMAP)

	jmapConfig := &cobra.Command{
		Use:   "jmap-config <account-id>",
		Short: "Change an existing JMAP account's settings in place (only the flags you pass change; an empty value clears)",
		Args:  cobra.ExactArgs(1),
		RunE:  func(c *cobra.Command, args []string) error { return runAccountJMAPConfig(c, args[0]) },
	}
	jmapConfig.Flags().String("push-transport", "", "push transport: auto|eventsource|websocket")
	jmapConfig.Flags().Int("sync-limit", 0, "initial per-mailbox thread sync limit (0 restores the default of 200)")
	jmapConfig.Flags().String("ca-cert", "", "PEM CA certificate path to trust for private-LAN TLS servers")
	jmapConfig.Flags().String("webmail", "", "webmail URL for browser links")
	for _, role := range jmapRoleFlags {
		jmapConfig.Flags().String(role+"-mailbox", "", "JMAP mailboxId override for "+role)
	}

	jmapCredentials := &cobra.Command{
		Use:   "jmap-credentials <account-id>",
		Short: "Replace an existing JMAP account's password or token (read from stdin; tested before saving)",
		Args:  cobra.ExactArgs(1),
		RunE:  func(c *cobra.Command, args []string) error { return runAccountJMAPCredentials(c, args[0]) },
	}
	jmapCredentials.Flags().String("auth", "", "authentication method: basic|bearer (default: keep the current one)")
	jmapCredentials.Flags().String("username", "", "login username for Basic auth if different from the email")
	jmapCredentials.Flags().Bool("secret-stdin", false, "read the password or bearer token from stdin without a TTY prompt")

	cmd.AddCommand(setup, addGroup, addGmail, addMicrosoft, addIMAP, addJMAP, list, remove, reauth, jmapConfig, jmapCredentials)
	return cmd
}

func runAccountSetupGoogle(c *cobra.Command, _ []string) error {
	jsonPath, _ := c.Flags().GetString("client-json")
	stdinJSON, _ := c.Flags().GetBool("stdin-json")
	clientID, _ := c.Flags().GetString("client-id")
	clientSecret, _ := c.Flags().GetString("client-secret")

	var creds oauth.ClientCreds
	switch {
	case stdinJSON:
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		parsed, err := oauth.ParseClientJSON(raw)
		if err != nil {
			return err
		}
		creds = parsed
	case jsonPath != "":
		raw, err := readUserFile(jsonPath)
		if err != nil {
			return err
		}
		parsed, err := oauth.ParseClientJSON(raw)
		if err != nil {
			return err
		}
		creds = parsed
	case strings.TrimSpace(clientID) != "" && strings.TrimSpace(clientSecret) != "":
		creds = oauth.ClientCreds{
			ClientID:     strings.TrimSpace(clientID),
			ClientSecret: strings.TrimSpace(clientSecret),
		}
	default:
		return fmt.Errorf("pass --client-json <file>, --stdin-json, or --client-id + --client-secret")
	}

	if err := oauth.SaveDefaultClientCreds("google", creds); err != nil {
		return err
	}
	fmt.Println(i18n.T("Google OAuth client saved."))
	notifyDaemonReload()
	return nil
}

func runAccountSetupMicrosoft(c *cobra.Command, _ []string) error {
	clientID, _ := c.Flags().GetString("client-id")
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return fmt.Errorf("pass --client-id <Application (client) ID from Azure>")
	}
	if err := oauth.SaveDefaultClientCreds("microsoft", oauth.ClientCreds{ClientID: clientID}); err != nil {
		return err
	}
	fmt.Println(i18n.T("Microsoft OAuth client saved."))
	notifyDaemonReload()
	return nil
}

func runAccountAddIMAP(c *cobra.Command, email string) error {
	cfg := accounts.IMAPConfig{}
	if presetKey, _ := c.Flags().GetString("preset"); presetKey != "" {
		found := false
		for _, p := range accounts.IMAPPresets() {
			if p.Key == presetKey {
				cfg.Host, cfg.Port, cfg.Security = p.Host, p.Port, p.Security
				cfg.SMTPHost, cfg.SMTPPort = p.SMTPHost, p.SMTPPort
				cfg.WebmailURL = p.WebmailURL
				if p.Note != "" {
					fmt.Println(i18n.T("Note:"), p.Note)
				}
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("unknown preset %q", presetKey)
		}
	}
	if v, _ := c.Flags().GetString("host"); v != "" {
		cfg.Host = v
	}
	if v, _ := c.Flags().GetInt("port"); v != 0 {
		cfg.Port = v
	}
	if v, _ := c.Flags().GetString("security"); v != "" {
		cfg.Security = v
	}
	cfg.Username, _ = c.Flags().GetString("username")
	if v, _ := c.Flags().GetString("smtp-host"); v != "" {
		cfg.SMTPHost = v
	}
	if v, _ := c.Flags().GetInt("smtp-port"); v != 0 {
		cfg.SMTPPort = v
	}
	if v, _ := c.Flags().GetString("webmail"); v != "" {
		cfg.WebmailURL = v
	}

	fmt.Print(i18n.T("Password (or app password): "))
	pw, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	if err != nil {
		return err
	}

	return withDB(func(ctx context.Context, db *ent.Client) error {
		fmt.Println(i18n.T("Testing the IMAP connection…"))
		res, err := accounts.AddIMAP(ctx, db, cfg, email, string(pw))
		if err != nil {
			return err
		}
		if res.Created {
			fmt.Printf(i18n.T("Account %s added (%s).\n"), res.Email, res.AccountID)
		} else {
			fmt.Printf(i18n.T("Account %s updated (%s).\n"), res.Email, res.AccountID)
		}
		notifyDaemonReload()
		return nil
	})
}

func runAccountAddJMAP(c *cobra.Command, email string) error {
	cfg := accounts.JMAPConfig{}
	if presetKey, _ := c.Flags().GetString("preset"); presetKey != "" {
		found := false
		for _, p := range accounts.JMAPPresets() {
			if p.Key == presetKey {
				cfg.SessionURL = p.SessionURL
				cfg.AuthMethod = p.AuthMethod
				cfg.WebmailURL = p.WebmailURL
				if p.Note != "" {
					fmt.Println(i18n.T("Note:"), p.Note)
				}
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("unknown JMAP preset %q (stalwart|fastmail|custom)", presetKey)
		}
	}
	if v, _ := c.Flags().GetString("server"); v != "" {
		cfg.SessionURL = v
	}
	if v, _ := c.Flags().GetString("auth"); v != "" {
		cfg.AuthMethod = v
	}
	if v, _ := c.Flags().GetString("username"); v != "" {
		cfg.Username = v
	}
	if v, _ := c.Flags().GetString("account-id"); v != "" {
		cfg.AccountID = v
	}
	if v, _ := c.Flags().GetString("webmail"); v != "" {
		cfg.WebmailURL = v
	}
	if v, _ := c.Flags().GetString("push-transport"); v != "" {
		cfg.PushTransport = v
	}
	if v, _ := c.Flags().GetString("ca-cert"); v != "" {
		cfg.CACertPath = v
	}
	if v, _ := c.Flags().GetInt("sync-limit"); v > 0 {
		cfg.InitialMailboxLimit = v
	}
	if v, _ := c.Flags().GetString("inbox-mailbox"); v != "" {
		cfg.RoleOverrides.Inbox = v
	}
	if v, _ := c.Flags().GetString("archive-mailbox"); v != "" {
		cfg.RoleOverrides.Archive = v
	}
	if v, _ := c.Flags().GetString("trash-mailbox"); v != "" {
		cfg.RoleOverrides.Trash = v
	}
	if v, _ := c.Flags().GetString("junk-mailbox"); v != "" {
		cfg.RoleOverrides.Junk = v
	}
	if v, _ := c.Flags().GetString("sent-mailbox"); v != "" {
		cfg.RoleOverrides.Sent = v
	}
	if v, _ := c.Flags().GetString("drafts-mailbox"); v != "" {
		cfg.RoleOverrides.Drafts = v
	}

	if strings.EqualFold(strings.TrimSpace(cfg.AuthMethod), accounts.JMAPAuthOAuth) {
		clientID, _ := c.Flags().GetString("client-id")
		clientSecret, _ := c.Flags().GetString("client-secret")
		scopes, _ := c.Flags().GetStringSlice("oauth-scope")
		clientID = strings.TrimSpace(clientID)
		clientSecret = strings.TrimSpace(clientSecret)
		if clientID == "" {
			return fmt.Errorf("--client-id is required when using --auth oauth")
		}
		appCfg, err := config.Load()
		if err != nil {
			return err
		}
		norm, err := accounts.NormalizeJMAPSessionURL(cfg.SessionURL)
		if err != nil {
			return err
		}
		cfg.SessionURL = norm
		cfg.AuthMethod = accounts.JMAPAuthOAuth
		oauthHC, err := accounts.JMAPOAuthHTTPClient(cfg)
		if err != nil {
			return err
		}
		return withDB(func(ctx context.Context, db *ent.Client) error {
			meta, err := oauth.DiscoverJMAPOAuth(ctx, norm, oauthHC)
			if err != nil {
				return err
			}
			ep := oauth.JMAPEndpoints(meta, scopes)
			cfg.OAuthIssuer = meta.Issuer
			cfg.OAuthAuthURL = ep.Endpoint.AuthURL
			cfg.OAuthTokenURL = ep.Endpoint.TokenURL
			cfg.OAuthScopes = ep.Scopes

			fmt.Println(i18n.T("Opening the browser to authorize the account…"))
			creds := oauth.ClientCreds{ClientID: clientID, ClientSecret: clientSecret}
			broker := oauth.NewBrokerFor(ep, clientID, clientSecret, appCfg.OAuthBindAddr)
			exchangeCtx := ctx
			if oauthHC != nil {
				exchangeCtx = context.WithValue(ctx, oauth2.HTTPClient, oauthHC)
			}
			tok, err := broker.Authorize(exchangeCtx)
			if err != nil {
				return err
			}
			res, err := accounts.FinishJMAPOAuth(ctx, db, cfg, email, creds, tok)
			if err != nil {
				return err
			}
			if res.Created {
				fmt.Printf(i18n.T("Account %s added (%s).\n"), res.Email, res.AccountID)
			} else {
				fmt.Printf(i18n.T("Account %s re-authorized (%s).\n"), res.Email, res.AccountID)
			}
			notifyDaemonReload()
			return nil
		})
	}

	var secret string
	if fromStdin, _ := c.Flags().GetBool("secret-stdin"); fromStdin {
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		secret = strings.TrimRight(string(raw), "\r\n")
	} else {
		if strings.EqualFold(strings.TrimSpace(cfg.AuthMethod), accounts.JMAPAuthBearer) {
			fmt.Print(i18n.T("API or bearer token: "))
		} else {
			fmt.Print(i18n.T("Password (or app password): "))
		}
		pw, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return err
		}
		secret = string(pw)
	}

	return withDB(func(ctx context.Context, db *ent.Client) error {
		fmt.Println(i18n.T("Testing the JMAP connection…"))
		res, err := accounts.AddJMAP(ctx, db, cfg, email, secret)
		if err != nil {
			return err
		}
		if res.Created {
			fmt.Printf(i18n.T("Account %s added (%s).\n"), res.Email, res.AccountID)
		} else {
			fmt.Printf(i18n.T("Account %s updated (%s).\n"), res.Email, res.AccountID)
		}
		notifyDaemonReload()
		return nil
	})
}

func withDB(fn func(ctx context.Context, db *ent.Client) error) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	dbPath := cfg.DatabasePath
	if dbPath == "" {
		dbPath = paths.DatabasePath()
	}
	ctx := context.Background()
	db, err := repo.OpenFile(ctx, dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	keyring.SetFallbackDB(db)
	return fn(ctx, db)
}

func runAccountAddMicrosoft(clientID string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	return withDB(func(ctx context.Context, db *ent.Client) error {
		accts, _ := db.Account.Query().Where(entaccount.TypeEQ(entaccount.TypeMicrosoft)).All(ctx)
		creds, err := oauth.ResolveMicrosoftClient(clientID, cfg.MicrosoftClientID, accountIDStringsByType(accts, entaccount.TypeMicrosoft)...)
		if err != nil {
			return err
		}
		if strings.TrimSpace(clientID) != "" {
			_ = oauth.SaveDefaultClientCreds("microsoft", creds)
		}
		fmt.Println(i18n.T("Opening the browser to authorize the account…"))
		broker := oauth.NewBrokerFor(oauth.MicrosoftEndpoints, creds.ClientID, "", cfg.OAuthBindAddr)
		tok, err := broker.Authorize(ctx)
		if err != nil {
			return err
		}
		res, err := accounts.FinishMicrosoft(ctx, db, creds, tok)
		if err != nil {
			return err
		}
		if res.Created {
			fmt.Printf(i18n.T("Account %s added (%s).\n"), res.Email, res.AccountID)
		} else {
			fmt.Printf(i18n.T("Account %s re-authorized (%s).\n"), res.Email, res.AccountID)
		}
		notifyDaemonReload()
		return nil
	})
}

func runAccountAddGmail(clientJSONPath string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	var explicit oauth.ClientCreds
	if clientJSONPath != "" {
		raw, err := readUserFile(clientJSONPath)
		if err != nil {
			return err
		}
		explicit, err = oauth.ParseClientJSON(raw)
		if err != nil {
			return err
		}
	}

	return withDB(func(ctx context.Context, db *ent.Client) error {
		accts, _ := db.Account.Query().Where(entaccount.TypeEQ(entaccount.TypeGmail)).All(ctx)
		creds, err := oauth.ResolveGoogleClient(
			explicit,
			cfg.GoogleClientID,
			cfg.GoogleClientSecret,
			accountIDStringsByType(accts, entaccount.TypeGmail)...,
		)
		if err != nil {
			return err
		}
		if explicit.ClientID != "" && explicit.ClientSecret != "" {
			_ = oauth.SaveDefaultClientCreds("google", creds)
		}
		fmt.Println(i18n.T("Opening the browser to authorize the account…"))
		broker := oauth.NewBroker(creds.ClientID, creds.ClientSecret, cfg.OAuthBindAddr)
		tok, err := broker.Authorize(ctx)
		if err != nil {
			return err
		}
		res, err := accounts.FinishGmail(ctx, db, creds, tok)
		if err != nil {
			return err
		}
		if res.Created {
			fmt.Printf(i18n.T("Account %s added (%s).\n"), res.Email, res.AccountID)
		} else {
			fmt.Printf(i18n.T("Account %s re-authorized (%s).\n"), res.Email, res.AccountID)
		}
		notifyDaemonReload()
		return nil
	})
}

func runAccountRemove(id string) error {
	return withDB(func(ctx context.Context, db *ent.Client) error {
		uid, err := parseUUID(id)
		if err != nil {
			return fmt.Errorf("bad account id: %w", err)
		}
		if err := db.Account.DeleteOneID(uid).Exec(ctx); err != nil {
			return err
		}
		for _, key := range []string{
			keyring.KeyOAuthToken,
			keyring.KeyOAuthClient,
			keyring.KeyAgentOAuthToken,
			keyring.KeyAgentOAuthClient,
			keyring.KeyIMAPPassword,
			keyring.KeySMTPPassword,
			keyring.KeyJMAPSecret,
		} {
			_ = keyring.Delete(id, key)
		}
		_ = oauth.DeleteAgentAccount(id)
		fmt.Println(i18n.T("Account removed (the remote mailbox is untouched)."))
		notifyDaemonReload()
		return nil
	})
}

func runAccountReauth(id string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	return withDB(func(ctx context.Context, db *ent.Client) error {
		uid, err := parseUUID(id)
		if err != nil {
			return fmt.Errorf("bad account id: %w", err)
		}
		acct, err := db.Account.Get(ctx, uid)
		if err != nil {
			return err
		}
		explicit, _ := oauth.LoadClientCreds(id)
		allAccts, _ := db.Account.Query().All(ctx)
		authCtx := ctx
		var creds oauth.ClientCreds
		var broker *oauth.Broker
		switch acct.Type {
		case entaccount.TypeMicrosoft:
			creds, err = oauth.ResolveMicrosoftClient(explicit.ClientID, cfg.MicrosoftClientID, accountIDStringsByType(allAccts, entaccount.TypeMicrosoft)...)
			if err != nil {
				return err
			}
			broker = oauth.NewBrokerFor(oauth.MicrosoftEndpoints, creds.ClientID, "", cfg.OAuthBindAddr)
		case entaccount.TypeGmail:
			creds, err = oauth.ResolveGoogleClient(explicit, cfg.GoogleClientID, cfg.GoogleClientSecret, accountIDStringsByType(allAccts, entaccount.TypeGmail)...)
			if err != nil {
				return err
			}
			broker = oauth.NewBroker(creds.ClientID, creds.ClientSecret, cfg.OAuthBindAddr)
		case entaccount.TypeJmap:
			jmapCfg, jerr := accounts.JMAPConfigFromMap(acct.Config, acct.Email)
			if jerr != nil {
				return jerr
			}
			if jmapCfg.AuthMethod != accounts.JMAPAuthOAuth {
				return fmt.Errorf("re-authentication applies to OAuth accounts only; use `dmail account jmap-credentials %s` to change a JMAP password or token", id)
			}
			if strings.TrimSpace(explicit.ClientID) == "" || jmapCfg.OAuthAuthURL == "" || jmapCfg.OAuthTokenURL == "" {
				return fmt.Errorf("missing JMAP OAuth configuration for %s", acct.Email)
			}
			creds = explicit
			ep := oauth.Endpoints{
				Endpoint: oauth2.Endpoint{
					AuthURL:  jmapCfg.OAuthAuthURL,
					TokenURL: jmapCfg.OAuthTokenURL,
				},
				Scopes: jmapCfg.OAuthScopes,
			}
			broker = oauth.NewBrokerFor(ep, creds.ClientID, creds.ClientSecret, cfg.OAuthBindAddr)
			if authCtx, err = accounts.WithJMAPOAuthHTTPClient(ctx, jmapCfg); err != nil {
				return err
			}
		default:
			return fmt.Errorf("re-authentication applies to OAuth accounts only; re-add an IMAP account to change its password")
		}
		tok, err := broker.Authorize(authCtx)
		if err != nil {
			return err
		}
		if err := oauth.SaveToken(id, tok); err != nil {
			return err
		}
		if err := oauth.SaveClientCreds(id, creds); err != nil {
			return err
		}
		_, err = db.Account.UpdateOneID(uid).
			SetStatus("active").
			SetLastError("").
			Save(ctx)
		if err != nil {
			return err
		}
		fmt.Println(i18n.T("Account re-authenticated."))
		notifyDaemonReload()
		return nil
	})
}

// notifyDaemonReload pokes a running daemon; silence if there is none.
func notifyDaemonReload() {
	if err := callSimple("system.reload", nil); err == nil {
		fmt.Println(i18n.T("Daemon reloaded."))
	} else {
		fmt.Println(i18n.T("(Daemon not running; changes apply when it starts.)"))
	}
}

// jmapRoleFlags are the mailbox roles that `--<role>-mailbox` overrides.
var jmapRoleFlags = []string{"inbox", "archive", "trash", "junk", "sent", "drafts"}

func runAccountJMAPConfig(c *cobra.Command, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return fmt.Errorf("bad account id: %w", err)
	}
	return withDB(func(ctx context.Context, db *ent.Client) error {
		acct, err := db.Account.Get(ctx, uid)
		if err != nil {
			return err
		}
		current, err := accounts.JMAPConfigFromMap(acct.Config, acct.Email)
		if err != nil {
			return err
		}
		flags := c.Flags()
		var patch accounts.JMAPConfigPatch
		if flags.Changed("push-transport") {
			v, _ := flags.GetString("push-transport")
			patch.PushTransport = &v
		}
		if flags.Changed("sync-limit") {
			v, _ := flags.GetInt("sync-limit")
			patch.InitialMailboxLimit = &v
		}
		if flags.Changed("ca-cert") {
			v, _ := flags.GetString("ca-cert")
			patch.CACertPath = &v
		}
		if flags.Changed("webmail") {
			v, _ := flags.GetString("webmail")
			patch.WebmailURL = &v
		}
		ov := current.RoleOverrides
		rolesChanged := false
		for _, role := range jmapRoleFlags {
			if !flags.Changed(role + "-mailbox") {
				continue
			}
			v, _ := flags.GetString(role + "-mailbox")
			v = strings.TrimSpace(v)
			switch role {
			case "inbox":
				ov.Inbox = v
			case "archive":
				ov.Archive = v
			case "trash":
				ov.Trash = v
			case "junk":
				ov.Junk = v
			case "sent":
				ov.Sent = v
			case "drafts":
				ov.Drafts = v
			}
			rolesChanged = true
		}
		if rolesChanged {
			patch.RoleOverrides = &ov
		}
		if patch == (accounts.JMAPConfigPatch{}) {
			return fmt.Errorf("nothing to change: pass at least one setting flag")
		}
		if _, err := accounts.UpdateJMAPConfig(ctx, db, uid, patch); err != nil {
			return err
		}
		fmt.Printf(i18n.T("Account %s updated (%s).\n"), acct.Email, acct.ID)
		notifyDaemonReload()
		return nil
	})
}

func runAccountJMAPCredentials(c *cobra.Command, id string) error {
	uid, err := parseUUID(id)
	if err != nil {
		return fmt.Errorf("bad account id: %w", err)
	}
	authMethod, _ := c.Flags().GetString("auth")
	username, _ := c.Flags().GetString("username")
	var secret string
	if stdin, _ := c.Flags().GetBool("secret-stdin"); stdin {
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		secret = strings.TrimRight(string(raw), "\r\n")
	} else {
		if strings.EqualFold(strings.TrimSpace(authMethod), accounts.JMAPAuthBearer) {
			fmt.Print(i18n.T("API or bearer token: "))
		} else {
			fmt.Print(i18n.T("Password (or app password): "))
		}
		pw, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return err
		}
		secret = string(pw)
	}
	if secret == "" {
		return fmt.Errorf("a password or token is required")
	}
	return withDB(func(ctx context.Context, db *ent.Client) error {
		fmt.Println(i18n.T("Testing the JMAP connection…"))
		res, err := accounts.UpdateJMAPCredentials(ctx, db, uid, secret, username, authMethod)
		if err != nil {
			return err
		}
		fmt.Printf(i18n.T("Account %s updated (%s).\n"), res.Email, res.AccountID)
		notifyDaemonReload()
		return nil
	})
}
