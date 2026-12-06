package i18n

import (
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

//go:embed locales/*.json
var localeFS embed.FS

var (
	catalog map[string]string
	lang    string
)

func init() {
	Load(DetectLang())
}

func DetectLang() string {
	for _, env := range []string{"FMPM_LANG", "LC_ALL", "LC_MESSAGES", "LANG"} {
		if v := os.Getenv(env); v != "" {
			if strings.HasPrefix(strings.ToLower(v), "zh") {
				return "zh_CN"
			}
			return "en_US"
		}
	}
	return "zh_CN"
}

func Load(code string) {
	lang = code
	raw, err := localeFS.ReadFile("locales/" + code + ".json")
	if err != nil {
		raw, _ = localeFS.ReadFile("locales/en_US.json")
	}
	m := make(map[string]string)
	_ = json.Unmarshal(raw, &m)
	catalog = m
}

func Lang() string {
	return lang
}

func T(key string, args ...any) string {
	tmpl, ok := catalog[key]
	if !ok {
		tmpl = key
	}
	if len(args) == 0 {
		return tmpl
	}
	return fmt.Sprintf(tmpl, args...)
}
