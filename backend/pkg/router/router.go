package router

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	mapping "github.com/MicrosoftStudentChapter/Link-Generator/pkg/mapping"
	"github.com/gorilla/mux"
	"github.com/redis/go-redis/v9"
	qrcode "github.com/skip2/go-qrcode"
)

var Mem *redis.Client

type RequestBody struct {
	Link     string `json:"link"`
	ShortURL string `json:"shortURL"`
	Expiry   string `json:"expiry"`
}

func GetAllLinks(w http.ResponseWriter, r *http.Request) {
	ctx := context.Background()
	links := mapping.GetAllLinks(ctx, Mem)
	page, err := template.ParseFiles("./go-templates/view.html")
	if err != nil {
		fmt.Println(err)
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("Internal Server Error"))
		return
	}
	w.WriteHeader(http.StatusOK)
	if len(links) == 0 {
		w.Write([]byte("No links found"))
		return
	}
	var linksData []string
	for _, link := range links {
		// w.Write([]byte(fmt.Sprintf("%s - %s\n", link.ShortURL, link.Link)))
		linksData = append(linksData, fmt.Sprintf("%s - %s\n", link.ShortURL, link.Link))
	}
	page.Execute(w, linksData)
}

func HandleRouting(w http.ResponseWriter, r *http.Request) {
	ctx := context.Background()
	link := r.URL.Path[1:]
	target := mapping.GetURL(link, ctx, Mem)
	if target == "" {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("Welcome to MLSC Link Generator! This link is not yet created."))
		return
	}
	// Count the click in the background so the redirect is never slowed down
	// or failed by analytics. We must NOT use r.Context() here: it is cancelled
	// as soon as the handler returns, so the Redis call would be aborted.
	conn := Mem
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := mapping.RecordClick(ctx, conn, link); err != nil {
			log.Println("record click failed:", err)
		}
	}()
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func AddLink(w http.ResponseWriter, r *http.Request) {
	ctx := context.Background()
	body, _ := io.ReadAll(r.Body)
	var req RequestBody
	_ = json.Unmarshal(body, &req)
	link, err := mapping.AddURL(req.Link, req.ShortURL, req.Expiry, ctx, Mem)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		fmt.Println(err)
		w.WriteHeader(http.StatusInternalServerError)
		// w.Write([]byte(err.Error()))
		json.NewEncoder(w).Encode(link)
		return
	}
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(link)
}

// QRCode returns a PNG QR of the full short URL: GET /qr/{alias}?size=256
func QRCode(w http.ResponseWriter, r *http.Request) {
	alias := mux.Vars(r)["alias"]
	if mapping.GetURL(alias, r.Context(), Mem) == "" {
		http.Error(w, "link not found", http.StatusNotFound)
		return
	}

	size := 256 // default; clamp to [128, 1024]
	if v, err := strconv.Atoi(r.URL.Query().Get("size")); err == nil {
		size = v
	}
	if size < 128 {
		size = 128
	}
	if size > 1024 {
		size = 1024
	}

	base := os.Getenv("BASE_URL")
	if base == "" {
		base = "http://localhost:4000"
	}
	shortURL := strings.TrimRight(base, "/") + "/" + url.PathEscape(alias)

	png, err := qrcode.Encode(shortURL, qrcode.Medium, size)
	if err != nil {
		log.Println("qr encode failed:", err)
		http.Error(w, "could not generate QR", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Write(png)
}

// Stats returns click analytics as JSON: GET /stats/{alias}
func Stats(w http.ResponseWriter, r *http.Request) {
	stats, found, err := mapping.GetStats(r.Context(), Mem, mux.Vars(r)["alias"])
	if err != nil {
		log.Println("get stats failed:", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !found {
		http.Error(w, "link not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(stats)
}
