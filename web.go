package tools

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	reScript   = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`)
	reStyle    = regexp.MustCompile(`(?is)<style[^>]*>.*?</style>`)
	reComment  = regexp.MustCompile(`(?s)<!--.*?-->`)
	reBreaks   = regexp.MustCompile(`(?i)<br\s*/?>|</(p|div|li|h[1-6]|tr|section|article)>`)
	reTags     = regexp.MustCompile(`(?s)<[^>]+>`)
	reSpaces   = regexp.MustCompile(`[ \t\r\f\v]+`)
	reNewlines = regexp.MustCompile(`\n\s*\n\s*\n+`)
)

func htmlToText(s string) string {
	s = reScript.ReplaceAllString(s, "")
	s = reStyle.ReplaceAllString(s, "")
	s = reComment.ReplaceAllString(s, "")
	s = reBreaks.ReplaceAllString(s, "\n")
	s = reTags.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = reSpaces.ReplaceAllString(s, " ")
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	s = strings.Join(lines, "\n")
	s = reNewlines.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func registerWeb(r *Registry) {
	r.Register(&Tool{
		Name:        "fetch_url",
		Description: "Fetch a web page (documentation, references) and return its text content. HTML is converted to plain text.",
		Parameters: schema(map[string]any{
			"url":       prop("string", "http(s) URL to fetch"),
			"max_chars": prop("integer", "Maximum characters to return (default 20000)"),
		}, "url"),
		Check: func(a Args, env *Env) Check {
			return Check{NeedsApproval: true, Title: "Fetch URL", Preview: a.String("url")}
		},
		Run: runFetch,
	})

	r.Register(&Tool{
		Name: "remember",
		Description: "Save a short, durable fact about the user or project (preferences, conventions, decisions) " +
			"to long-term memory. It will be available in future sessions. Do not store secrets.",
		Parameters: schema(map[string]any{
			"text": prop("string", "The fact to remember, in one or two sentences"),
		}, "text"),
		Run: func(_ context.Context, a Args, env *Env) (string, error) {
			if env.Remember == nil {
				return "", errors.New("memory is not available")
			}
			if err := env.Remember(a.String("text")); err != nil {
				return "", err
			}
			return "Saved to long-term memory.", nil
		},
	})
}

func runFetch(ctx context.Context, a Args, env *Env) (string, error) {
	raw := strings.TrimSpace(a.String("url"))
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("url must be a valid http(s) URL")
	}
	max := a.Int("max_chars", 20000)
	if max < 500 {
		max = 20000
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "NUSagent/1.0 (+https://github.com/nusagent/nusagent)")
	req.Header.Set("Accept", "text/html,text/plain,application/json,text/markdown;q=0.9,*/*;q=0.5")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 3<<20))
	if err != nil {
		return "", err
	}
	text := string(body)
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "html") || strings.HasPrefix(strings.TrimSpace(text), "<!") || strings.HasPrefix(strings.TrimSpace(text), "<html") {
		text = htmlToText(text)
	}
	if len(text) > max {
		text = text[:max] + fmt.Sprintf("\n\n… [truncated, %d more characters]", len(text)-max)
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d from %s\n%s", resp.StatusCode, raw, text)
	}
	return fmt.Sprintf("URL: %s\nStatus: %d\n\n%s", raw, resp.StatusCode, text), nil
}
