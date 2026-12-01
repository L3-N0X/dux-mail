// Package accounts owns account provisioning: the in-app OAuth setup
// guide (served over IPC to the GUI wizard, pattern borrowed from
// dankcalendar) and the finish step shared by the CLI and the wizard.
package accounts

// SetupStep is one step of the guided "bring your own OAuth client"
// wizard. Screenshot filenames are resolved by the GUI relative to its
// assets/gmail-setup directory; missing files degrade silently.
type SetupStep struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	URL         string `json:"url,omitempty"`
	URLLabel    string `json:"urlLabel,omitempty"`
	Screenshot  string `json:"screenshot,omitempty"`
	// Note is an optional callout rendered alongside the step.
	Note string `json:"note,omitempty"`
}

// GmailSetupSteps walks the user through creating their own Google OAuth
// desktop client. Done once. The app starts in testing mode with the user
// as its only test user; the final step publishes it to production because
// Google expires refresh tokens of testing-mode apps every 7 days, which
// would force a re-auth weekly. Publishing needs no verification for
// personal use — the consent screen just shows an "unverified app" warning.
func GmailSetupSteps() []SetupStep {
	return []SetupStep{
		{
			Title:       "Create a Google Cloud project",
			Description: "Pick any name (e.g. \"dux-mail\"). You'll only do this once.",
			URL:         "https://console.cloud.google.com/projectcreate",
			URLLabel:    "Open Google Cloud Console",
		},
		{
			Title:       "Enable the Gmail API",
			Description: "With the new project selected, click \"Enable\" on the Gmail API page.",
			URL:         "https://console.cloud.google.com/apis/library/gmail.googleapis.com",
			URLLabel:    "Enable Gmail API",
			Note:        "Ignore the \"Create credentials\" button the console shows afterwards — it steers you toward a service account or API key, which Dux Mail cannot use. The right credential is an OAuth client ID (Desktop app), created in the later steps after the consent screen is configured.",
		},
		{
			Title:       "Enable the People API",
			Description: "Enable the People API so the two read-only contacts permissions requested by Dux Mail can feed compose autocomplete. Correspondents found in cached mail are also suggested.",
			URL:         "https://console.cloud.google.com/apis/library/people.googleapis.com",
			URLLabel:    "Enable People API",
		},
		{
			Title:       "Configure the Google Auth Platform",
			Description: "Click \"Get started\" on the overview page. App name: anything (e.g. \"Dux Mail\"). User support email: your own address. Audience: \"External\". Then agree and finish the initial configuration.",
			URL:         "https://console.cloud.google.com/auth/overview",
			URLLabel:    "Open Google Auth Platform",
		},
		{
			Title:       "Declare the permissions Dux Mail uses",
			Description: "On Data Access, add gmail.modify, gmail.send, contacts.readonly and contacts.other.readonly. These must match the permissions requested during sign-in; Dux Mail never asks for the unrestricted mail.google.com scope.",
			URL:         "https://console.cloud.google.com/auth/scopes",
			URLLabel:    "Open Data Access",
			Note:        "Mail modification and sending power triage and replies. Both contacts permissions are read-only and only power recipient suggestions.",
		},
		{
			Title:       "Add yourself as a test user",
			Description: "On the Audience page, under \"Test users\" click \"Add users\" and enter the Gmail address you want Dux Mail to watch. Only test users can sign in while the app is unpublished.",
			URL:         "https://console.cloud.google.com/auth/audience",
			URLLabel:    "Open Audience page",
		},
		{
			Title:       "Create an OAuth client (desktop mail)",
			Description: "On the Clients page click \"Create client\" (in older consoles: Credentials → Create credentials → OAuth client ID), choose \"Desktop app\", and create it. Leave \"Use this client for an AI-powered agent\" UNCHECKED for this human desktop mail client, then copy or download the JSON for the next step.",
			URL:         "https://console.cloud.google.com/auth/clients",
			URLLabel:    "Open Clients page",
			Note:        "Application type must be \"Desktop app\" — NOT a service account, API key, or web application. Using dmail mcp with AI agents on Gmail? Finish adding your mail account here first (Client 1), then create a second Desktop client with \"Use this client for an AI-powered agent\" checked and configure it in Settings → AI / MCP (or run \"dmail mcp auth setup\" / \"dmail mcp auth guide\").",
		},
		{
			Title:       "Publish the app (skip the 7-day token expiry)",
			Description: "On the Audience page click \"Publish app\" and confirm. Google expires the tokens of testing-mode apps every 7 days, which would make Dux Mail ask you to re-authenticate weekly. Do NOT submit for verification — for personal use it isn't needed.",
			URL:         "https://console.cloud.google.com/auth/audience",
			URLLabel:    "Open Audience page",
			Note:        "If \"Publish app\" is disabled, complete Branding first (app name, support email, homepage URL, privacy policy URL, authorized domain — leave App logo empty), Save, then publish here. After publishing, the Google consent screen shows \"Google hasn't verified this app\" — click Advanced, then \"Go to Dux Mail (unsafe)\" and continue.",
		},
	}
}
