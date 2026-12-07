package main

import "time"

// ImportSource matches the enum: 0=manual import, 1=AI intake, 2=user submission
type ImportSource int

const (
	ImportManual     ImportSource = 0
	ImportAI         ImportSource = 1
	ImportSubmission ImportSource = 2
)

// UserRole 0=super admin (built-in admin), 1=admin
type UserRole int

// Submission states (Links.SubmissionState): normal links are 0; only public submissions enter 1/2/3.
const (
	SubmissionNone     = 0
	SubmissionPending  = 1
	SubmissionApproved = 2
	SubmissionRejected = 3
)

const (
	RoleSuperAdmin UserRole = 0
	RoleAdmin      UserRole = 1
)

// RoleName returns the role name shared by JWT and the frontend
func (r UserRole) String() string {
	if r == RoleSuperAdmin {
		return "SuperAdmin"
	}
	return "Admin"
}

// ---------- Entities (database rows) ----------

type User struct {
	ID           int
	Username     string
	PasswordHash string
	Role         UserRole
	MfaSecret    *string
	MfaEnabled   bool
	TokenVersion int
	CreatedAt    time.Time
}

type Link struct {
	ID           int
	SortOrder    int
	LinkType     string
	GroupName    string
	Title        string
	URL          string
	ExtractCode  *string
	ExpireAt     *string
	Platform     *string
	Version      *string
	Remark       *string
	Summary      *string
	CreatedAt    time.Time
	ImportSource ImportSource
	IsHidden     bool
	IsDeleted    bool
	// SubmissionState: 0=normal link, 1=pending review, 2=approved, 3=rejected
	SubmissionState int
	// SubmissionID: submission batch number (one submission = one batch of 1-10 items);
	// nil for normal links
	SubmissionID *int
	// PendingTags: tags written by the user during submission (JSON array); only converted
	// into real tags after approval
	PendingTags string
	LibraryID   *int
	LibraryName *string
	// IconURL is the site's favicon address, resolved once when the link is saved
	// (see site_icon.go). Empty means "no usable icon": the list then falls back to
	// the import-source badge instead of showing a broken image.
	IconURL string
}

type Tag struct {
	ID   int
	Name string
}

type PublishLibrary struct {
	ID              int
	Name            string
	Description     *string
	VisibleOnWeb    bool
	VisibleOnClient bool
	SortOrder       int
	IsDeleted       bool
	CreatedAt       time.Time
	LinkCount       int
}

type LlmConfig struct {
	ID           int
	Name         string
	Protocol     string
	RetryPolicy  string
	MaxRetries   int
	RetryOn      string
	ApiEndpoint  string
	ApiKey       string
	Model        string
	ModelsJson   string
	IsConfigured bool
	IsDefault    bool
	UpdatedAt    time.Time
}

// ---------- DTOs (JSON contract, all camelCase) ----------

type SubLinkDto struct {
	URL   string  `json:"url"`
	Title *string `json:"title"`
}

type LinkDto struct {
	ID                int          `json:"id"`
	SortOrder         int          `json:"sortOrder"`
	LinkType          string       `json:"linkType"`
	GroupName         string       `json:"groupName"`
	Title             string       `json:"title"`
	URL               string       `json:"url"`
	IconURL           string       `json:"iconUrl"`
	Urls              []string     `json:"urls"`
	ExtractCode       *string      `json:"extractCode"`
	ExpireAt          *string      `json:"expireAt"`
	Platform          *string      `json:"platform"`
	Version           *string      `json:"version"`
	Remark            *string      `json:"remark"`
	Summary           *string      `json:"summary"`
	CreatedAt         string       `json:"createdAt"`
	ImportSource      ImportSource `json:"importSource"`
	ImportSourceLabel string       `json:"importSourceLabel"`
	SubLinks          []SubLinkDto `json:"subLinks"`
	Tags              []string     `json:"tags"`
	IsHidden          bool         `json:"isHidden"`
	IsDeleted         bool         `json:"isDeleted"`
	LibraryID         *int         `json:"libraryId"`
	LibraryName       *string      `json:"libraryName"`
	CheckStatus       string       `json:"checkStatus"`
	CheckStatusLabel  string       `json:"checkStatusLabel"`
	CheckHTTP         int          `json:"checkHttp"`
	CheckError        string       `json:"checkError"`
	CheckLatency      int          `json:"checkLatency"`
	CheckedAt         *string      `json:"checkedAt"`
}

type PagedResult struct {
	Items      []LinkDto `json:"items"`
	Total      int       `json:"total"`
	Page       int       `json:"page"`
	PageSize   int       `json:"pageSize"`
	TotalPages int       `json:"totalPages"`
}

type LibraryDto struct {
	ID              int     `json:"id"`
	Name            string  `json:"name"`
	Description     *string `json:"description"`
	VisibleOnWeb    bool    `json:"visibleOnWeb"`
	VisibleOnClient bool    `json:"visibleOnClient"`
	SortOrder       int     `json:"sortOrder"`
	LinkCount       int     `json:"linkCount"`
	CreatedAt       string  `json:"createdAt"`
}

type LibrarySaveRequest struct {
	Name            string  `json:"name"`
	Description     *string `json:"description"`
	VisibleOnWeb    bool    `json:"visibleOnWeb"`
	VisibleOnClient bool    `json:"visibleOnClient"`
	SortOrder       int     `json:"sortOrder"`
}

type DeleteLibraryRequest struct {
	Password string `json:"password"`
}

// LibraryOrderRequest rewrites library SortOrder following the array order
// (submitted when saving drag-and-drop ordering).
type LibraryOrderRequest struct {
	IDs []int `json:"ids"`
}

type LoginRequest struct {
	Username    string  `json:"username"`
	Password    string  `json:"password"`
	TotpCode    *string `json:"totpCode"`
	CaptchaID   *string `json:"captchaId"`
	CaptchaCode *string `json:"captchaCode"`
}

type LoginResponse struct {
	Token       string `json:"token"`
	Username    string `json:"username"`
	Role        string `json:"role"`
	MfaEnabled  bool   `json:"mfaEnabled"`
	MfaRequired bool   `json:"mfaRequired"`
}

type CaptchaDto struct {
	ID       string `json:"id"`
	Svg      string `json:"svg"`
	ImageURL string `json:"imageUrl"`
}

type MfaCheckDto struct {
	MfaEnabled bool `json:"mfaEnabled"`
}

type MfaSetupDto struct {
	Secret string `json:"secret"`
	QrURI  string `json:"qrUri"`
}

type MfaStatusDto struct {
	MfaEnabled bool `json:"mfaEnabled"`
}

type MfaDisableRequest struct {
	Code     *string `json:"code"`
	Password *string `json:"password"`
}

type ChangePasswordRequest struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
}

type UserDto struct {
	ID         int    `json:"id"`
	Username   string `json:"username"`
	Role       string `json:"role"`
	MfaEnabled bool   `json:"mfaEnabled"`
	CreatedAt  string `json:"createdAt"`
}

type CreateUserRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type LinkCreateRequest struct {
	LibraryID   *int         `json:"libraryId"`
	Title       string       `json:"title"`
	URL         string       `json:"url"`
	LinkType    *string      `json:"linkType"`
	GroupName   *string      `json:"groupName"`
	Platform    *string      `json:"platform"`
	Version     *string      `json:"version"`
	ExtractCode *string      `json:"extractCode"`
	ExpireAt    *string      `json:"expireAt"`
	Remark      *string      `json:"remark"`
	Summary     *string      `json:"summary"`
	Tags        []string     `json:"tags"`
	SubLinks    []SubLinkDto `json:"subLinks"`
}

type LinkUpdateRequest struct {
	LibraryID   *int     `json:"libraryId"`
	Title       *string  `json:"title"`
	URL         *string  `json:"url"`
	LinkType    *string  `json:"linkType"`
	GroupName   *string  `json:"groupName"`
	Platform    *string  `json:"platform"`
	Version     *string  `json:"version"`
	ExtractCode *string  `json:"extractCode"`
	ExpireAt    *string  `json:"expireAt"`
	Remark      *string  `json:"remark"`
	Summary     *string  `json:"summary"`
	Tags        []string `json:"tags"`
	// SubLinks is a pointer: nil = leave unchanged this time, empty array = clear all
	SubLinks *[]SubLinkDto `json:"subLinks"`
	IsHidden *bool         `json:"isHidden"`
}

type HiddenDto struct {
	Hidden bool `json:"hidden"`
}

type BatchIdsDto struct {
	IDs    []int `json:"ids"`
	Hidden bool  `json:"hidden"`
}

type MoveCopyLinksRequest struct {
	IDs             []int `json:"ids"`
	TargetLibraryID int   `json:"targetLibraryId"`
}

type PasteDto struct {
	Text string `json:"text"`
}

type LinkInfoDto struct {
	Title      string   `json:"title"`
	Recognized bool     `json:"recognized"`
	URL        string   `json:"url"`
	RawText    string   `json:"rawText"`
	LinkType   string   `json:"linkType"`
	GroupName  string   `json:"groupName"`
	Platform   string   `json:"platform"`
	Summary    string   `json:"summary"`
	Tags       []string `json:"tags"`
}

type CategoryOptionsDto struct {
	Groups    []string `json:"groups"`
	Platforms []string `json:"platforms"`
	Tags      []string `json:"tags"`
	LinkTypes []string `json:"linkTypes"`
}

type CategoryNameRequest struct {
	Name *string `json:"name"`
}

type CategoryRenameRequest struct {
	OldName *string `json:"oldName"`
	NewName *string `json:"newName"`
}

type CategoryBatchDeleteRequest struct {
	Names []string `json:"names"`
}

type CategoryBatchDeleteResult struct {
	Deleted []string `json:"deleted"`
	Skipped []string `json:"skipped"`
}

type FilterOptionsDto struct {
	Groups    []string `json:"groups"`
	Tags      []string `json:"tags"`
	Platforms []string `json:"platforms"`
}

// ---------- LLM ----------

type LlmConfigDto struct {
	ID           int      `json:"id"`
	Name         string   `json:"name"`
	Protocol     string   `json:"protocol"`
	RetryPolicy  string   `json:"retryPolicy"`
	MaxRetries   int      `json:"maxRetries"`
	RetryOn      []string `json:"retryOn"`
	ApiEndpoint  string   `json:"apiEndpoint"`
	ApiKey       string   `json:"apiKey"`
	Model        string   `json:"model"`
	Models       []string `json:"models"`
	IsConfigured bool     `json:"isConfigured"`
	IsDefault    bool     `json:"isDefault"`
	HasApiKey    bool     `json:"hasApiKey"`
}

type SetModelRequest struct {
	Model string `json:"model"`
}

type LlmModelDto struct {
	ID          string  `json:"id"`
	DisplayName *string `json:"displayName"`
}

type LlmModelsResult struct {
	Ok        bool          `json:"ok"`
	Message   string        `json:"message"`
	Models    []LlmModelDto `json:"models"`
	LatencyMs int64         `json:"latencyMs"`
}

// ---------- Excel import ----------

type ExcelImportStatus struct {
	Running         bool    `json:"running"`
	FileName        string  `json:"fileName"`
	Processed       int     `json:"processed"`
	Imported        int     `json:"imported"`
	Skipped         int     `json:"skipped"`
	Failed          int     `json:"failed"`
	Message         string  `json:"message"`
	CancelRequested bool    `json:"cancelRequested"`
	StartedAt       *string `json:"startedAt"`
	FinishedAt      *string `json:"finishedAt"`
}

// ---------- AI enrichment ----------

type BatchEnrichRequest struct {
	Mode        string `json:"mode"`        // missing=enrich missing only (default) / all=everything
	Limit       int    `json:"limit"`       // max items this run, <=0 treated as 100; ignored when linkIds is set
	Concurrency int    `json:"concurrency"` // concurrency 1-8, default 3
	LibraryID   int    `json:"libraryId"`   // 0=all
	LinkIDs     []int  `json:"linkIds"`     // when non-empty, only process these IDs (table selections)
}

type BatchEnrichStatus struct {
	Running         bool    `json:"running"`
	Mode            string  `json:"mode"`
	Selected        int     `json:"selected"` // items passed via table selection; 0 means by range/limit
	Total           int     `json:"total"`
	Processed       int     `json:"processed"`
	Succeeded       int     `json:"succeeded"`
	Failed          int     `json:"failed"`
	Skipped         int     `json:"skipped"`
	Message         string  `json:"message"`
	StartedAt       *string `json:"startedAt"`
	FinishedAt      *string `json:"finishedAt"`
	CancelRequested bool    `json:"cancelRequested"`
}

type ExportPackageRequest struct {
	Password string `json:"password"`
}

type DedupeRequest struct {
	Scope     string `json:"scope"`
	LibraryID *int   `json:"libraryId"`
	DryRun    bool   `json:"dryRun"`
}

type DedupeResult struct {
	Scanned    int               `json:"scanned"`
	Groups     int               `json:"groups"`
	Duplicates int               `json:"duplicates"`
	Removed    int               `json:"removed"`
	Kept       int               `json:"kept"`
	Samples    []DedupeSampleDto `json:"samples"`
	Message    string            `json:"message"`
}

type DedupeSampleDto struct {
	URL    string   `json:"url"`
	Count  int      `json:"count"`
	Titles []string `json:"titles"`
}

type LinkQuery struct {
	ID            int
	Q             string
	Group         string
	Tag           string
	Platform      string
	LinkType      string
	ImportSource  *ImportSource
	Groups        []string
	Tags          []string
	Platforms     []string
	ImportSources []ImportSource
	LibraryID     *int
	Channel       string
	Page          int
	PageSize      int
}

// APIError is the unified error body: { "message": "..." }
type APIError struct {
	Message string `json:"message"`
}

// ---------- Submission batches / IP rules / notification channels ----------

// SubmissionBatch records one submission (1-10 links) as a batch.
type SubmissionBatch struct {
	ID          int
	IP          string
	UserAgent   string
	LibraryID   *int
	ItemCount   int
	Status      int // 0 pending, 1 fully approved, 2 fully rejected, 3 partially approved
	Content     string
	CreatedAt   time.Time
	LibraryName string
}

// Batch statuses
const (
	BatchPending  = 0
	BatchApproved = 1
	BatchRejected = 2
	BatchPartial  = 3
)

// Submission IP rule kinds
const (
	IPRuleNone  = 0
	IPRuleWhite = 1
	IPRuleBlack = 2
)

// SubmitIpRule is an IP whitelist / blacklist entry.
type SubmitIpRule struct {
	ID        int
	IP        string
	Kind      int
	Note      string
	CreatedAt time.Time
}

// IPStat is one row of the per-IP submission leaderboard.
type IPStat struct {
	IP        string `json:"ip"`
	Batches   int    `json:"batches"`
	Items     int    `json:"items"`
	LastAt    string `json:"lastAt"`
	Kind      int    `json:"kind"` // 1 whitelist / 2 blacklist / 0 none
	KindLabel string `json:"kindLabel"`
	Note      string `json:"note"`
}

// SubmissionBatchDto is one row of the admin batch list.
type SubmissionBatchDto struct {
	ID          int    `json:"id"`
	Code        string `json:"code"` // S202612030042 (S + submission date + 4 random digits); the UI shows this uniformly
	IP          string `json:"ip"`
	ItemCount   int    `json:"itemCount"`
	Status      int    `json:"status"`
	StatusLabel string `json:"statusLabel"`
	LibraryName string `json:"libraryName"`
	CreatedAt   string `json:"createdAt"`
	Preview     string `json:"preview"` // title of the first item, for humans scanning the list
}

// SubmissionItemDto is one submitted item within a batch.
type SubmissionItemDto struct {
	ID          int      `json:"id"`
	LinkType    string   `json:"linkType"`
	Title       string   `json:"title"`
	URL         string   `json:"url"`
	GroupName   string   `json:"groupName"`
	Platform    string   `json:"platform"`
	Version     string   `json:"version"`
	Remark      string   `json:"remark"`
	Tags        []string `json:"tags"`
	SubLinks    []string `json:"subLinks"`
	ExtractCode string   `json:"extractCode"`
	State       int      `json:"state"`
	StateLabel  string   `json:"stateLabel"`
}

// SubmissionBatchDetail is the batch detail: batch info plus all its items.
type SubmissionBatchDetail struct {
	Batch SubmissionBatchDto  `json:"batch"`
	Items []SubmissionItemDto `json:"items"`
}

// SubmitIpRuleRequest sets a whitelist / blacklist entry.
type SubmitIpRuleRequest struct {
	IP   string `json:"ip"`
	Kind int    `json:"kind"`
	Note string `json:"note"`
}

// NotifyConfig is the notification channel config (single row).
type NotifyConfig struct {
	DingEnabled  bool
	DingWebhook  string
	DingSecret   string
	MailEnabled  bool
	SmtpHost     string
	SmtpPort     int
	SmtpUser     string
	SmtpPassword string
	MailFrom     string
	MailTo       string
	UseTLS       bool
	Template     string
	UpdatedAt    time.Time
}

// NotifyConfigDto is sent to the frontend: password-like fields only return a mask flag,
// never plaintext.
type NotifyConfigDto struct {
	DingEnabled  bool   `json:"dingEnabled"`
	DingWebhook  string `json:"dingWebhook"`
	DingSecret   string `json:"dingSecret"`
	MailEnabled  bool   `json:"mailEnabled"`
	SmtpHost     string `json:"smtpHost"`
	SmtpPort     int    `json:"smtpPort"`
	SmtpUser     string `json:"smtpUser"`
	SmtpPassword string `json:"smtpPassword"`
	MailFrom     string `json:"mailFrom"`
	MailTo       string `json:"mailTo"`
	UseTLS       bool   `json:"useTls"`
	Template     string `json:"template"`
	HasPassword  bool   `json:"hasPassword"`
}

// NotifyConfigRequest saves notification config; an empty password field means "keep unchanged".
type NotifyConfigRequest struct {
	DingEnabled  bool   `json:"dingEnabled"`
	DingWebhook  string `json:"dingWebhook"`
	DingSecret   string `json:"dingSecret"`
	MailEnabled  bool   `json:"mailEnabled"`
	SmtpHost     string `json:"smtpHost"`
	SmtpPort     int    `json:"smtpPort"`
	SmtpUser     string `json:"smtpUser"`
	SmtpPassword string `json:"smtpPassword"`
	MailFrom     string `json:"mailFrom"`
	MailTo       string `json:"mailTo"`
	UseTLS       bool   `json:"useTls"`
	Template     string `json:"template"`
}
