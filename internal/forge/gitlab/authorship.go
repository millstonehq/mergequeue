package gitlab

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

type commitAuthor struct {
	name, email string
}

// authorship takes commit identities from the pinned MR history in the clone.
func (f *Forge) authorship(ctx context.Context, iid int, base, head string) (commitAuthor, []commitAuthor, string, error) {
	mr, err := f.mergeRequest(ctx, iid)
	if err != nil {
		return commitAuthor{}, nil, "", err
	}
	if mr.Author == nil || mr.Author.ID == 0 || mr.Author.Username == "" {
		return commitAuthor{}, nil, "", fmt.Errorf("MR !%d has no author account", iid)
	}
	instance, err := url.Parse(f.cfg.BaseURL)
	if err != nil {
		return commitAuthor{}, nil, "", err
	}
	name := mr.Author.Name
	if name == "" {
		name = mr.Author.Username
	}
	noreply := fmt.Sprintf("%d-%s@users.noreply.%s", mr.Author.ID, mr.Author.Username, instance.Hostname())
	author := commitAuthor{name, noreply}
	raw, err := f.git.run(ctx, nil, "log", "-z", "--format=%an%x00%ae", base+".."+head)
	if err != nil {
		return commitAuthor{}, nil, "", err
	}
	fields := strings.Split(raw, "\x00")
	var authors []commitAuthor
	var matchingEmail string
	ambiguous := false
	for i := 0; i+1 < len(fields); i += 2 {
		c := commitAuthor{fields[i], fields[i+1]}
		authors = append(authors, c)
		if strings.EqualFold(c.name, name) && c.email != "" {
			ambiguous = ambiguous || (matchingEmail != "" && !strings.EqualFold(matchingEmail, c.email))
			matchingEmail = c.email
		}
	}
	if !ambiguous && matchingEmail != "" {
		author.email = matchingEmail
	}
	return author, authors, mr.Description, nil
}

func addCoauthors(message, description string, author commitAuthor, authors []commitAuthor) string {
	seen := map[string]bool{strings.ToLower(author.email): true}
	appendAuthor := func(c commitAuthor) {
		key := strings.ToLower(c.email)
		if seen[key] || c.name == "" || c.email == "" ||
			strings.ContainsAny(c.name, "<>\r\n\x00") || strings.ContainsAny(c.email, "<> \t\r\n\x00") ||
			!strings.Contains(c.email, "@") || skipDirective.MatchString(c.email) {
			return
		}
		// Keep arbitrary description prose out of the commit and apply the
		// same safeguards as the subject to names supplied by the MR.
		message += fmt.Sprintf("\nCo-authored-by: %s <%s>", commitTitle(c.name), c.email)
		seen[key] = true
	}
	for line := range strings.Lines(description) {
		token, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || !strings.EqualFold(token, "Co-authored-by") || !strings.HasSuffix(value, ">") {
			continue
		}
		start := strings.LastIndex(value, "<")
		if start >= 0 {
			appendAuthor(commitAuthor{strings.TrimSpace(value[:start]), strings.TrimSpace(value[start+1 : len(value)-1])})
		}
	}
	for _, c := range authors {
		appendAuthor(c)
	}
	return message
}
