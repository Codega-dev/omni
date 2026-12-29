package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"

	"example.com/omni-plugin-wiki/internal/validate"
	"github.com/ricochet2200/glimmer/icons/material"
)

// contentConfig is what the operator lets pages hold, as written in the settings
// (see configs/wiki-plugin.ini), with the defaults in place of what is left out.
type contentConfig struct {
	imageHosts   string // WIKI_IMAGE_HOSTS
	inlineImages string // WIKI_INLINE_IMAGES
	iconsFile    string // WIKI_ICONS_FILE
}

const (
	anyHost       = "*"
	noHost        = "-"
	inlineRefuse  = "refuse"
	inlineAllowed = "allow"
)

// parseContentConfig reads the settings.
//
// **On a host written as an address, or a word that is no choice:** an error that
// names the setting.
func parseContentConfig(get func(string) string) (contentConfig, error) {
	c := contentConfig{imageHosts: get("WIKI_IMAGE_HOSTS"), inlineImages: strings.ToLower(get("WIKI_INLINE_IMAGES")), iconsFile: get("WIKI_ICONS_FILE")}
	if c.imageHosts == "" {
		c.imageHosts = anyHost
	}
	for _, h := range c.hosts() {
		if strings.ContainsAny(h, "/:*@ ") {
			return c, fmt.Errorf("WIKI_IMAGE_HOSTS: %q is not the name of a host, such as example.com", h)
		}
	}
	switch c.inlineImages {
	case "":
		c.inlineImages = inlineAllowed
	case inlineRefuse, inlineAllowed:
	default:
		return c, fmt.Errorf("WIKI_INLINE_IMAGES: %q is not %s or %s", c.inlineImages, inlineRefuse, inlineAllowed)
	}
	return c, nil
}

// hosts are the hosts WIKI_IMAGE_HOSTS names.
func (c contentConfig) hosts() []string {
	if c.imageHosts == anyHost || c.imageHosts == noHost {
		return nil
	}
	var out []string
	for _, h := range strings.Split(c.imageHosts, ",") {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, h)
		}
	}
	return out
}

// policy is what the validator holds pages to.
//
// **On an icons file that cannot be read:** it is logged and no icon is checked.
// The names in it would be wrongly refused otherwise.
func (c contentConfig) policy() validate.Policy {
	p := validate.Policy{
		OnlyImageHosts: c.imageHosts != anyHost && c.imageHosts != "",
		ImageHosts:     c.hosts(),
		NoInlineImages: c.inlineImages == inlineRefuse,
		Icons:          material.Names(),
	}
	if c.iconsFile == "" {
		return p
	}
	var more map[string]json.RawMessage
	raw, err := os.ReadFile(c.iconsFile)
	if err == nil {
		err = json.Unmarshal(raw, &more)
	}
	if err != nil {
		log.Printf("wiki plugin: WIKI_ICONS_FILE: %v — icon names are not checked", err)
		p.Icons = nil
		return p
	}
	p.OwnIcons = true
	for name := range more {
		p.Icons = append(p.Icons, name)
	}
	return p
}
