package provider

// content.go registers the content connectors an agentic marketing site
// publishes through (Contentful). Customer-held tokens on the per-user
// /v1/connection plane, verified live via keyVerify.
//
// Netlify graduated to an org-scoped dual-path (OAuth2 + API token)
// Infrastructure connector in clouds.go.

func init() {
	// Contentful — headless CMS. A Content Management API (CMA) token is a bearer
	// credential, verified by listing the spaces it can reach.
	register(&Provider{
		ID: "contentful", Name: "Contentful",
		Description: "Headless CMS. Connect with a Content Management API token.",
		Category:    "Content", Scope: userScope,
		Secrets: []string{apiKeySecret},
		Verify: keyVerify(keySpec{
			provider: "contentful",
			origin:   constOrigin("CONTENTFUL_API_BASE", "https://api.contentful.com"),
			path:     "/spaces", place: bearer, minLen: 8,
		}),
	})
}
