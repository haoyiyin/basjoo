//go:build tools

// Package tools pins dependencies that later lanes import but Wave 0 does not
// yet reference. Blank imports keep them in go.mod / go.sum after `go mod tidy`.
package tools

import (
	_ "codeberg.org/readeck/go-readability/v2"
	_ "github.com/JohannesKaufmann/html-to-markdown/v2"
	_ "github.com/chromedp/chromedp"
	_ "github.com/coder/websocket"
	_ "github.com/golang-jwt/jwt/v5"
	_ "github.com/google/uuid"
	_ "github.com/ledongthuc/pdf"
	_ "github.com/xuri/excelize/v2"
	_ "golang.org/x/crypto/bcrypt"
	_ "golang.org/x/net/html"
	_ "golang.org/x/text/width"
	_ "gopkg.in/yaml.v3"
	_ "modernc.org/sqlite"
)
