package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

const (
	frontPageURL      = "https://hn.algolia.com/api/v1/search?tags=front_page&hitsPerPage=30"
	maxFrontPageBytes = 1 << 20
)

type story struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Site     string `json:"site"`
	Points   int    `json:"points"`
	Comments int    `json:"comments"`
	URL      string `json:"-"` // never shown to the model: the brief takes its links from here
}

// fetchFrontPage reads the Hacker News front page from its public search API, which needs no key.
// It is host code with a fixed address. A tool that lets a model choose the address must use tools/http instead.
func fetchFrontPage(ctx context.Context, address string) ([]story, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch front page: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch front page: %s", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFrontPageBytes))
	if err != nil {
		return nil, fmt.Errorf("read front page: %w", err)
	}
	return parseFrontPage(raw)
}

func parseFrontPage(raw []byte) ([]story, error) {
	var page struct {
		Hits []struct {
			ObjectID    string `json:"objectID"`
			Title       string `json:"title"`
			URL         string `json:"url"`
			Points      int    `json:"points"`
			NumComments int    `json:"num_comments"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return nil, fmt.Errorf("decode front page: %w", err)
	}
	stories := make([]story, 0, len(page.Hits))
	for _, h := range page.Hits {
		if h.ObjectID == "" || h.Title == "" {
			continue
		}
		// Ask HN posts have no link of their own, so they link to their discussion.
		link, err := url.Parse(h.URL)
		if err != nil || (link.Scheme != "https" && link.Scheme != "http") || link.Host == "" {
			link = &url.URL{Scheme: "https", Host: "news.ycombinator.com", Path: "/item", RawQuery: url.Values{"id": {h.ObjectID}}.Encode()}
		}
		stories = append(stories, story{
			ID: h.ObjectID, Title: oneLine(h.Title), Site: link.Hostname(),
			Points: h.Points, Comments: h.NumComments, URL: link.String(),
		})
	}
	return stories, nil
}

// oneLine removes line breaks and control characters, so that text from outside cannot drive the terminal.
func oneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}
