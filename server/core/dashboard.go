// SPDX-License-Identifier: MPL-2.0

package core

import (
	"encoding/json"
	"errors"
	"time"
)

var ErrDashboardNotFound = errors.New("Dashboard Not Found")

const TMP_DASHBOARD_PREFIX = "shaper-tmp."

type Dashboard struct {
	ID             string     `db:"id" json:"id"`
	FolderID       *string    `db:"folder_id" json:"folderId,omitempty"`
	Path           string     `json:"path,omitempty"`
	Name           string     `db:"name" json:"name"`
	Content        string     `db:"content" json:"content"`
	CreatedAt      time.Time  `db:"created_at" json:"createdAt"`
	UpdatedAt      time.Time  `db:"updated_at" json:"updatedAt"`
	CreatedBy      *string    `db:"created_by" json:"createdBy,omitempty"`
	UpdatedBy      *string    `db:"updated_by" json:"updatedBy,omitempty"`
	Visibility     *string    `db:"visibility" json:"visibility,omitempty"`
	PasswordHash   *string    `db:"password_hash" json:"-"`
	ShareUpdatedAt *time.Time `db:"share_updated_at" json:"-"`
	ShareRevision  string     `db:"-" json:"-"`
}

type GetResult struct {
	Name           string    `json:"name"`
	Visibility     *string   `json:"visibility,omitempty"`
	Sections       []Section `json:"sections"`
	MinTimeValue   int64     `json:"minTimeValue"`
	MaxTimeValue   int64     `json:"maxTimeValue"`
	ReloadAt       int64     `json:"reloadAt"`
	HeaderImage    *string   `json:"headerImage,omitempty"`
	FooterLink     *string   `json:"footerLink,omitempty"`
	FooterLinkText *string   `json:"footerLinkText,omitempty"`
	UnsetVariables []string  `json:"unsetVariables,omitempty"`
	CSS            *string   `json:"css,omitempty"`
}

type TabOption struct {
	Value   string  `json:"value"`
	Label   string  `json:"label"`
	Hint    *string `json:"hint,omitempty"`
	Tooltip *string `json:"tooltip,omitempty"`
	Class   *string `json:"class,omitempty"`
}

type Section struct {
	Title      *string     `json:"title"`
	Subtitle   *string     `json:"subtitle,omitempty"`
	Tooltip    *string     `json:"tooltip,omitempty"`
	Class      *string     `json:"class,omitempty"`
	Type       string      `json:"type"`
	Queries    []Query     `json:"queries"`
	Variable   string      `json:"variable,omitempty"`
	ActiveTab  string      `json:"activeTab,omitempty"`
	IsTopLevel bool        `json:"isTopLevel,omitempty"`
	Tabs       []TabOption `json:"tabs,omitempty"`
	Sections   []Section   `json:"sections,omitempty"`
}

func (s Section) MarshalJSON() ([]byte, error) {
	if s.Type == "tabs" {
		tabs := s.Tabs
		if tabs == nil {
			tabs = []TabOption{}
		}
		sections := s.Sections
		if sections == nil {
			sections = []Section{}
		}
		return json.Marshal(struct {
			Title      *string     `json:"title,omitempty"`
			Subtitle   *string     `json:"subtitle,omitempty"`
			Tooltip    *string     `json:"tooltip,omitempty"`
			Class      *string     `json:"class,omitempty"`
			Type       string      `json:"type"`
			Variable   string      `json:"variable"`
			ActiveTab  string      `json:"activeTab,omitempty"`
			IsTopLevel bool        `json:"isTopLevel,omitempty"`
			Tabs       []TabOption `json:"tabs"`
			Sections   []Section   `json:"sections"`
		}{
			Title:      s.Title,
			Subtitle:   s.Subtitle,
			Tooltip:    s.Tooltip,
			Class:      s.Class,
			Type:       s.Type,
			Variable:   s.Variable,
			ActiveTab:  s.ActiveTab,
			IsTopLevel: s.IsTopLevel,
			Tabs:       tabs,
			Sections:   sections,
		})
	}
	type sectionAlias Section
	return json.Marshal(sectionAlias(s))
}

type Rows [][]any

type Query struct {
	Render  Render   `json:"render"`
	Columns []Column `json:"columns"`
	Rows    Rows     `json:"rows"`
}

type Render struct {
	Type            string          `json:"type"`
	Label           *string         `json:"label"`
	Subtitle        *string         `json:"subtitle,omitempty"`
	Tooltip         *string         `json:"tooltip,omitempty"`
	Class           *string         `json:"class,omitempty"`
	Link            *string         `json:"link,omitempty"`
	LinkNewTab      bool            `json:"linkNewTab,omitempty"`
	DefaultValue    any             `json:"defaultValue,omitempty"`
	GaugeCategories []GaugeCategory `json:"gaugeCategories,omitempty"`
	MarkLines       []MarkLine      `json:"markLines,omitempty"`
	// ClipYAxis is set for LINECHART_CLIP. The UI then starts the y-axis at
	// dataMin - 0.1*(dataMax-dataMin), clamped to 0 when dataMin >= 0.
	ClipYAxis bool `json:"clipYAxis,omitempty"`
}

type GaugeCategory struct {
	From  float64 `json:"from"`
	To    float64 `json:"to"`
	Label string  `json:"label,omitempty"`
	Color string  `json:"color,omitempty"`
}

type MarkLine struct {
	IsYaxis bool   `json:"isYAxis"`
	Value   any    `json:"value"`
	Label   string `json:"label,omitempty"`
}

type renderInfo struct {
	Type            string
	Label           *string
	Subtitle        *string
	Tooltip         *string
	IndexAxisIndex  *int
	ValueAxisIndex  *int
	CategoryIndex   *int
	ColorIndex      *int
	BandLowerIndex  *int
	BandUpperIndex  *int
	ValueIndex      *int
	FromIndex       *int
	ToIndex         *int
	LabelIndex      *int
	HintIndex       *int
	Download        string
	DownloadIdIndex *int
	CompareIndex    *int
	ValueSize       string
	TrendIndex      []int
	GaugeCategories []GaugeCategory
	MarkLines       []MarkLine
	ClipYAxis       bool
}

type Column struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Nullable bool   `json:"nullable"`
	Tag      string `json:"tag"`
}
