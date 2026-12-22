package facts

// QuotaSnapshot is the structured quota v1 payload emitted by /internal/auth/{auth_id}/probe.
type QuotaSnapshot struct {
	SchemaVersion int           `json:"schema_version"`
	Authoritative bool          `json:"authoritative"`
	Windows       []QuotaWindow `json:"windows"`
}

// QuotaWindow represents one rate-limit or credit quota window in QuotaSnapshot.
type QuotaWindow struct {
	WindowCode        string            `json:"window_code"`
	DurationMinutes   int               `json:"duration_minutes"`
	UsedPercent       float64           `json:"used_percent"`
	RemainingPercent  float64           `json:"remaining_percent"`
	ResetAt           int64             `json:"reset_at,omitempty"`
	Status            string            `json:"status"`
	ThresholdExceeded bool              `json:"threshold_exceeded"`
	Scope             *QuotaWindowScope `json:"scope,omitempty"`
	LimitGroup        string            `json:"limit_group,omitempty"`
	Detail            map[string]any    `json:"detail,omitempty"`
}

// QuotaWindowScope identifies the model or shared quota bucket for a window.
type QuotaWindowScope struct {
	ModelID       string `json:"model_id,omitempty"`
	GroupBucketID string `json:"group_bucket_id,omitempty"`
}

// ClampPercent clamps a percentage value into [0, 100].
func ClampPercent(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}
