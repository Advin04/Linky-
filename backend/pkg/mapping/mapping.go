package mapping

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

type Link struct {
	Link     string `redis:"Link" json:"link"`
	ShortURL string `redis:"ShortURL" json:"shortURL"`
}

func AddURL(linkURL string, shortURL string, exp string, ctx context.Context, conn *redis.Client) (Link, error) {
	existingMap := conn.HGetAll(ctx, shortURL).Val()
	if len(existingMap) != 0 {
		if existingMap["Link"] == linkURL {
			return Link{
				Link:     existingMap["Link"],
				ShortURL: existingMap["ShortURL"],
			}, nil
		} else {
			return Link{}, fmt.Errorf("shortURL already exists")
		}
	}
	linkPattern := "^[a-zA-Z0-9 -]+$"
	match, err := regexp.MatchString(linkPattern, shortURL)
	if err != nil {
		fmt.Println(err)
		return Link{}, err
	}
	if !match {
		return Link{}, fmt.Errorf("invalid link url")
	}
	existingPaths := []string{"about", "community", "events", "gallery", "team", "sponsors", "health", "links"}
	for _, path := range existingPaths {
		if path == shortURL {
			return Link{}, fmt.Errorf("link already exists on website")
		}
	}
	mapping := Link{
		Link:     linkURL,
		ShortURL: shortURL,
	}
	err = conn.HSet(ctx, shortURL, mapping).Err()
	if err != nil {
		return Link{}, err
	}
	if exp != "" {
		expiry, err := time.Parse(time.RFC3339, exp)
		if err != nil {
			return Link{}, err
		}
		_, err = conn.Expire(ctx, shortURL, time.Until(expiry)).Result()
		if err != nil {
			return Link{}, err
		}
	}
	return mapping, nil
}

func GetURL(shortURL string, ctx context.Context, conn *redis.Client) string {
	mapping := conn.HGetAll(ctx, shortURL).Val()
	if mapping == nil {
		return "Link not found"
	}
	return mapping["Link"]
}

func GetAllLinks(ctx context.Context, conn *redis.Client) []Link {
	var links []Link
	var cursor uint64
	for {
		keys, next, err := conn.Scan(ctx, cursor, "*", 100).Result()
		if err != nil {
			break
		}
		for _, key := range keys {
			link := conn.HGetAll(ctx, key).Val()
			links = append(links, Link{
				Link:     link["Link"],
				ShortURL: link["ShortURL"],
			})
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}
	return links
}

// recordClickScript runs atomically inside Redis. It only touches the hash if
// the link still exists, so an expired/deleted alias is never recreated as a
// half-empty "ghost" hash (which would later break AddURL and GetAllLinks).
var recordClickScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 then
  redis.call('HINCRBY', KEYS[1], 'clicks', 1)
  redis.call('HSET', KEYS[1], 'last_accessed', ARGV[1])
end
return 0
`)

// RecordClick bumps the click counter and stores the last access time (RFC3339).
func RecordClick(ctx context.Context, conn *redis.Client, alias string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	return recordClickScript.Run(ctx, conn, []string{alias}, now).Err()
}

type Stats struct {
	Alias        string  `json:"alias"`
	URL          string  `json:"url"`
	Clicks       int64   `json:"clicks"`
	LastAccessed *string `json:"last_accessed"` // null until the first click
	ExpiresAt    *string `json:"expires_at"`    // null when the link never expires
}

// GetStats returns found=false when the alias does not exist (or has expired).
func GetStats(ctx context.Context, conn *redis.Client, alias string) (Stats, bool, error) {
	data, err := conn.HGetAll(ctx, alias).Result()
	if err != nil {
		return Stats{}, false, err
	}
	if data["Link"] == "" {
		return Stats{}, false, nil
	}
	stats := Stats{Alias: alias, URL: data["Link"]}
	stats.Clicks, _ = strconv.ParseInt(data["clicks"], 10, 64)
	if v := data["last_accessed"]; v != "" {
		stats.LastAccessed = &v
	}
	// PTTL: -1 = no expiry, -2 = key vanished between the two calls.
	ttl, err := conn.PTTL(ctx, alias).Result()
	if err != nil {
		return Stats{}, false, err
	}
	if ttl == -2 {
		return Stats{}, false, nil
	}
	if ttl > 0 {
		exp := time.Now().Add(ttl).UTC().Format(time.RFC3339)
		stats.ExpiresAt = &exp
	}
	return stats, true, nil
}
