package config

import (
	"encoding/json"
	"errors"
	"fmt"

	domainsale "github.com/shinderuman/kindle-automation/internal/domain/sale"
)

var ErrInvalidCheckerConfig = errors.New("invalid checker config")

type CheckerConfigs struct {
	SaleChecker          SaleCheckerConfig          `json:"SaleChecker"`
	NewReleaseChecker    NewReleaseCheckerConfig    `json:"NewReleaseChecker"`
	PaperToKindleChecker PaperToKindleCheckerConfig `json:"PaperToKindleChecker"`
	PaperGistError       error                      `json:"-"`
}

type SaleCheckerConfig struct {
	Enabled           bool   `json:"Enabled"`
	GistID            string `json:"GistID"`
	GistFilename      string `json:"GistFilename"`
	SaleThreshold     int    `json:"SaleThreshold"`
	PointPercent      int    `json:"PointPercent"`
	PriceChangeAmount int    `json:"PriceChangeAmount"`
}

type NewReleaseCheckerConfig struct {
	Enabled      bool   `json:"Enabled"`
	GistID       string `json:"GistID"`
	GistFilename string `json:"GistFilename"`
	MinPrice     int    `json:"MinPrice"`
}

type PaperToKindleCheckerConfig struct {
	Enabled      bool   `json:"Enabled"`
	GistID       string `json:"GistID"`
	GistFilename string `json:"GistFilename"`
}

type gistSettings struct {
	GistID       string
	GistFilename string
}

func DecodeCheckerConfigs(data []byte, section string, gistOnly bool) (CheckerConfigs, error) {
	var fields struct {
		SaleChecker, NewReleaseChecker, PaperToKindleChecker json.RawMessage
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return CheckerConfigs{}, fmt.Errorf("decode checker config: %w", err)
	}
	var result CheckerConfigs
	var target any
	var id, filename *string
	var raw json.RawMessage
	switch section {
	case "SaleChecker":
		target, id, filename = &result.SaleChecker, &result.SaleChecker.GistID, &result.SaleChecker.GistFilename
		raw = fields.SaleChecker
	case "NewReleaseChecker":
		target, id, filename = &result.NewReleaseChecker, &result.NewReleaseChecker.GistID, &result.NewReleaseChecker.GistFilename
		raw = fields.NewReleaseChecker
	case "PaperToKindleChecker":
		target, id, filename = &result.PaperToKindleChecker, &result.PaperToKindleChecker.GistID, &result.PaperToKindleChecker.GistFilename
		raw = fields.PaperToKindleChecker
	default:
		return CheckerConfigs{}, fmt.Errorf("%w: unknown section %s", ErrInvalidCheckerConfig, section)
	}
	if gistOnly {
		var gist gistSettings
		if err := decodeSection(raw, section, &gist); err != nil {
			return CheckerConfigs{}, err
		}
		*id, *filename = gist.GistID, gist.GistFilename
		return result, nil
	}
	var check struct{ Enabled bool }
	if err := decodeSection(raw, section, &check); err != nil || !check.Enabled {
		return result, err
	}
	if err := decodeSection(raw, section, target); err != nil {
		return CheckerConfigs{}, err
	}
	if section == "NewReleaseChecker" {
		var paper gistSettings
		result.PaperGistError = decodeSection(fields.PaperToKindleChecker, "PaperToKindleChecker", &paper)
		if result.PaperGistError == nil {
			result.PaperToKindleChecker.GistID, result.PaperToKindleChecker.GistFilename = paper.GistID, paper.GistFilename
		}
	}
	return result, nil
}

func decodeSection(raw json.RawMessage, section string, out any) error {
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode checker config %s: %w", section, err)
		}
	}
	return nil
}

func (c CheckerConfigs) Validate(section string) error {
	switch section {
	case "SaleChecker":
		if err := requireGist("SaleChecker", c.SaleChecker.GistID, c.SaleChecker.GistFilename); err != nil {
			return err
		}
		if c.SaleChecker.SaleThreshold <= 0 || c.SaleChecker.PointPercent <= 0 || c.SaleChecker.PriceChangeAmount <= 0 {
			return fmt.Errorf("%w: SaleChecker thresholds must be positive", ErrInvalidCheckerConfig)
		}
	case "NewReleaseChecker":
		if err := requireGist("NewReleaseChecker", c.NewReleaseChecker.GistID, c.NewReleaseChecker.GistFilename); err != nil {
			return err
		}
		if c.NewReleaseChecker.MinPrice <= 0 {
			return fmt.Errorf("%w: NewReleaseChecker.MinPrice must be positive", ErrInvalidCheckerConfig)
		}
	case "PaperToKindleChecker":
		if err := requireGist("PaperToKindleChecker", c.PaperToKindleChecker.GistID, c.PaperToKindleChecker.GistFilename); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: unknown section %s", ErrInvalidCheckerConfig, section)
	}
	return nil
}

func requireGist(name, id, filename string) error {
	if id == "" || filename == "" {
		return fmt.Errorf("%w: %s needs GistID and GistFilename", ErrInvalidCheckerConfig, name)
	}
	return nil
}

func (c CheckerConfigs) SaleThresholds() domainsale.Thresholds {
	return domainsale.Thresholds{
		SaleThreshold:     float64(c.SaleChecker.SaleThreshold),
		PointPercent:      float64(c.SaleChecker.PointPercent),
		PriceChangeAmount: float64(c.SaleChecker.PriceChangeAmount),
	}
}
