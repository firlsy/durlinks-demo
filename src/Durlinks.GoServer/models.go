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
	Disabled     bool
	TokenVersion int
	CreatedAt    time.Time
}

type Link struct {
	ID          int
	SortOrder   int
	LinkType    string
	GroupName   string
	Title       string
	URL         string
	ExtractCode *string
	ExpireAt    *string
	Platform    *string
	Version     *string
	Remark      *string
	Summary     *string
	MemoryPoint string // admin-only internal note (E round); NOT NULL DEFAULT ''
	// ManualOkAt/ManualOkBy: the 人工可用 mark — an admin vouched the
	// link works despite failing probes. While ManualOkAt is set,
	// CheckStatus='ok' / CheckSource='manual' and probe verdicts do
	// not land (checks.go). Admin-only, like MemoryPoint.
	ManualOkAt   *time.Time
	ManualOkBy   string
	CreatedAt    time.Time
	ImportSource ImportSource
	IsHidden     bool
	IsDeleted    bool
	// IsStarred marks a link the admin starred in the console (Phase 6 item 3);
	// StarredAt is when it was starred. StarredSort is the F-round manual
	// featured position: >0 sorts first ascending, 0 = not manually
	// ordered (those follow, newest-starred first). StarredAt is NULL
	// when not starred.
	IsStarred   bool
	StarredAt   *time.Time
	StarredSort int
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
	MemoryPoint       string       `json:"memoryPoint"` // admin-only; public query leaves ""
	CreatedAt         string       `json:"createdAt"`
	ImportSource      ImportSource `json:"importSource"`
	ImportSourceLabel string       `json:"importSourceLabel"`
	SubLinks          []SubLinkDto `json:"subLinks"`
	Tags              []string     `json:"tags"`
	IsHidden          bool         `json:"isHidden"`
	IsDeleted         bool         `json:"isDeleted"`
	// IsStarred / StarredAt are the featured-channel fields: the admin list
	// shows the star state, and the public list carries it so a featured
	// card can be told apart from a normal one.
	IsStarred bool    `json:"isStarred"`
	StarredAt *string `json:"starredAt"`
	// StarredSort is the manual featured position (admin-only like
	// ClickCount: the public list is ordered by it server-side but the
	// raw position is console state, so the public DTO leaves it 0).
	StarredSort int `json:"starredSort"`
	// ClickCount is the public-page click total (beacon-counted, main URL
	// only); LastClickedAt the most recent click. The admin list shows the
	// count; the public hot tab ranks by it.
	ClickCount    int     `json:"clickCount"`
	LastClickedAt *string `json:"lastClickedAt"`
	// Clicks7d is the last-7-days click sum (ClickDaily, today
	// included), admin-only like ClickCount: the public DTO never
	// fills it, so it stays 0 there.
	Clicks7d int `json:"clicks7d"`
	// AutoHiddenAt is set when Phase 3 auto-hide hid the row (3 consecutive
	// failed probes). It is admin-only: the public list never sees a hidden
	// row at all, and a manual hide leaves it NULL.
	AutoHiddenAt *string `json:"autoHiddenAt"`
	// SubmissionState is the review state (0 = not a submission, 1 = pending,
	// 2 = approved, 3 = rejected). M2 (global logic 2026-12-10): the admin
	// list needs it to tell a pending submission apart from a manual hide —
	// the two share IsHidden, but only a manual hide may be flipped.
	SubmissionState int `json:"submissionState"`
	// SubmissionID is the submission batch number, admin-only (the public
	// query leaves it 0 and omitempty drops it): the publish/featured/
	// categories 更多 menu uses it for the pending row's 去审核 jump
	// straight into that batch's review dialog.
	SubmissionID int `json:"submissionId,omitempty"`
	// CheckFailStreak counts consecutive failed probes (admin-only, like
	// the other probe details). It is what the admin list can show next
	// to an auto-hidden row, and what a healthy probe resets.
	CheckFailStreak int     `json:"checkFailStreak"`
	LibraryID       *int    `json:"libraryId"`
	LibraryName     *string `json:"libraryName"`
	// LibraryVisible is the web visibility of the link's library (nil when
	// the link has no library — the LEFT JOIN finds nothing). The admin
	// status column uses it to say "库不可见" / "无发布库" instead of
	// claiming a starred link is "可见" when the public featured tab can
	// never show it (featured-admin logic S2, 2026-12-11).
	LibraryVisible   *bool   `json:"libraryVisible"`
	CheckStatus      string  `json:"checkStatus"`
	CheckStatusLabel string  `json:"checkStatusLabel"`
	CheckSource      string  `json:"checkSource"`
	CheckHTTP        int     `json:"checkHttp"`
	CheckError       string  `json:"checkError"`
	CheckLatency     int     `json:"checkLatency"`
	CheckedAt        *string `json:"checkedAt"`
	// ManualOkAt/ManualOkBy are the 人工可用 mark (admin-only: the
	// public DTO leaves them nil/"" — visitors only see the resulting
	// CheckStatus='ok' as 检测可用， never who vouched for it).
	ManualOkAt *string `json:"manualOkAt"`
	ManualOkBy string  `json:"manualOkBy"`
	// ContentChangedAt/ContentChangeReason are the content-change
	// monitor flag (admin-only: the public DTO leaves them nil/"").
	ContentChangedAt    *string `json:"contentChangedAt"`
	ContentChangeReason string  `json:"contentChangeReason"`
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
	// SiteHidden is the master switch: a site-hidden library is invisible
	// everywhere except the manage-libraries dialog (data kept).
	SiteHidden bool   `json:"isSiteHidden"`
	SortOrder  int    `json:"sortOrder"`
	LinkCount  int    `json:"linkCount"`
	CreatedAt  string `json:"createdAt"`
}

type LibrarySaveRequest struct {
	Name            string  `json:"name"`
	Description     *string `json:"description"`
	VisibleOnWeb    bool    `json:"visibleOnWeb"`
	VisibleOnClient bool    `json:"visibleOnClient"`
	// Pointer so channel-only updates that omit it keep the current value.
	SiteHidden *bool `json:"isSiteHidden"`
	SortOrder  int   `json:"sortOrder"`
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
	// MfaToken is set only when the password step passed but the account has
	// MFA enabled: a short-lived challenge for the second step (/mfa). It is
	// not a session credential.
	MfaToken string `json:"mfaToken,omitempty"`
}

// MfaLoginRequest is the second login step: the challenge from step 1 plus
// the 6-digit code from the authenticator app.
type MfaLoginRequest struct {
	MfaToken string `json:"mfaToken"`
	Code     string `json:"code"`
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
	Secret  string `json:"secret"`
	QrURI   string `json:"qrUri"`
	QrImage string `json:"qrImage"`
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
	Disabled   bool   `json:"disabled"`
	CreatedAt  string `json:"createdAt"`
}

type CreateUserRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// ResetUserPasswordRequest is the super-admin reset of another admin's password.
// The target's sessions are invalidated (TokenVersion+1); resetting one's own
// password through this endpoint is forbidden — use change-password instead,
// which requires the current password.
type ResetUserPasswordRequest struct {
	Password string `json:"password"`
}

// ChangeUserRoleRequest is the super-admin role change (Phase 4-5 item 10).
// Role is the display name: "SuperAdmin" or "Admin".
type ChangeUserRoleRequest struct {
	Role string `json:"role"`
}

// SetUserDisabledRequest is the super-admin suspend/resume of an account
// (Phase 4-5 item 11). Disabling invalidates the target's sessions
// (TokenVersion+1); re-enabling does not need to. Disabled is a pointer so
// a missing field is a 400 instead of silently re-enabling the account.
type SetUserDisabledRequest struct {
	Disabled *bool `json:"disabled"`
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
	MemoryPoint *string      `json:"memoryPoint"`
	Tags        []string     `json:"tags"`
	SubLinks    []SubLinkDto `json:"subLinks"`
	// ReplaceID, when set, means "replace this auto-hidden link instead of
	// creating a new row": the admin confirmed the Phase 3 replace prompt
	// after the first call came back 409 auto_hidden_exists. The row must
	// be an auto-hidden match for the same URL (checked in the handler);
	// anything else is rejected.
	ReplaceID *int `json:"replaceId"`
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
	MemoryPoint *string  `json:"memoryPoint"` // nil = unchanged, "" = clear (Remark convention)
	Tags        []string `json:"tags"`
	// SubLinks is a pointer: nil = leave unchanged this time, empty array = clear all
	SubLinks *[]SubLinkDto `json:"subLinks"`
	IsHidden *bool         `json:"isHidden"`
	// ManualOk is the edit-form 人工可用 switch: nil = leave the mark
	// as-is (except a URL change clears it — the mark vouched for the
	// old address), true = (re)mark, false = clear the mark and return
	// the row to unchecked. Create deliberately has no such field: a
	// brand-new link is marked after saving, via the manual-ok endpoint.
	ManualOk *bool `json:"manualOk"`
}

type HiddenDto struct {
	Hidden bool `json:"hidden"`
}

// StarredDto is the body of POST /api/admin/links/{id}/star: an explicit
// value, not a toggle, so a double-click (or a retried request) cannot flip
// the star twice. Starred is a pointer so a missing field (empty body or
// {}) is a 400 instead of silently unstarring.
type StarredDto struct {
	Starred *bool `json:"starred"`
}

type BatchIdsDto struct {
	IDs    []int `json:"ids"`
	Hidden bool  `json:"hidden"`
}

// BatchStarDto is the body of POST /api/admin/links/batch/star: star or
// unstar every id in one go. Starred is a pointer for the same reason as
// StarredDto — a missing field must 400, not silently unstar the batch.
type BatchStarDto struct {
	IDs     []int `json:"ids"`
	Starred *bool `json:"starred"`
}

// ManualOkDto is the body of POST /api/admin/links/{id}/manual-ok: an
// explicit value, not a toggle (same rule as StarredDto). ManualOk is a
// pointer so a missing field is a 400 instead of silently clearing the
// mark and dropping the row back to unchecked.
type ManualOkDto struct {
	ManualOk *bool `json:"manualOk"`
}

// BatchManualOkDto is the body of POST /api/admin/links/batch/manual-ok.
type BatchManualOkDto struct {
	IDs      []int `json:"ids"`
	ManualOk *bool `json:"manualOk"`
}

// FeaturedOrderDto is the body of POST /api/admin/links/featured/order:
// the desired relative order of the listed featured links (usually the
// current admin page after an up/down move). The server merges it into
// the global featured order — unlisted rows keep their slots — and
// renumbers StarredSort 1..N in one transaction.
type FeaturedOrderDto struct {
	IDs []int `json:"ids"`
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
	// MemoryPoint carries the recognition draft (or the admin's edit of
	// it) back on import confirm; admin-only, never public.
	MemoryPoint string `json:"memoryPoint"`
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

// CategoryEmptyResult is the empty-item scan for one category kind. Empty
// holds dictionary entries referenced by zero undeleted links (whole-site
// hidden libraries included); Total is the dictionary size scanned.
type CategoryEmptyResult struct {
	Kind       string   `json:"kind"`
	Label      string   `json:"label"`
	Total      int      `json:"total"`
	Empty      []string `json:"empty"`
	EmptyCount int      `json:"emptyCount"`
}

type CategoryMergeRequest struct {
	From    *string  `json:"from"`
	To      *string  `json:"to"`
	Sources []string `json:"sources"`
}

type CategoryMergeResult struct {
	To      string                    `json:"to"`
	Moved   int                       `json:"moved"`
	Details []CategoryCaseMergeDetail `json:"details"`
}

type CategoryCaseMergeDetail struct {
	From  string `json:"from"`
	To    string `json:"to"`
	Moved int    `json:"moved"`
}

type CategoryCaseMergeResult struct {
	MergedGroups int                       `json:"mergedGroups"`
	Moved        int                       `json:"moved"`
	Details      []CategoryCaseMergeDetail `json:"details"`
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

// ReplaceLinkItem is one imported row that matches an auto-hidden failed
// link (Phase 3). The import skips it as a duplicate and reports it here,
// so the frontend can offer "replace the old failed link with this
// content" — never merge. The same shape is what the replace endpoint
// accepts, so the frontend sends the items back unchanged.
type ReplaceLinkItem struct {
	ExistingID    int          `json:"existingId"`
	ExistingTitle string       `json:"existingTitle"`
	URL           string       `json:"url"`
	Title         string       `json:"title"`
	LinkType      string       `json:"linkType"`
	GroupName     string       `json:"groupName"`
	Platform      *string      `json:"platform,omitempty"`
	Version       *string      `json:"version,omitempty"`
	ExtractCode   *string      `json:"extractCode,omitempty"`
	ExpireAt      *string      `json:"expireAt,omitempty"`
	Remark        *string      `json:"remark,omitempty"`
	Summary       *string      `json:"summary,omitempty"`
	MemoryPoint   *string      `json:"memoryPoint,omitempty"`
	SubLinks      []SubLinkDto `json:"subLinks,omitempty"`
	Tags          []string     `json:"tags,omitempty"`
	// SkipReason is set at candidate generation when this row cannot
	// actually replace the auto-hidden row (over a collection/text
	// cap, dangerous URL scheme): the frontend can disable the
	// replace action and show why instead of offering a replace the
	// endpoint would only skip. Empty means replaceable.
	SkipReason string `json:"skipReason,omitempty"`
}

type ExcelImportStatus struct {
	Running   bool   `json:"running"`
	FileName  string `json:"fileName"`
	Processed int    `json:"processed"`
	// Total is the number of parsed rows, set once parsing finishes (P3-7):
	// the progress bar divides processed by it; without it the frontend
	// fell back to processed/processsed and showed 100% from the start.
	Total           int     `json:"total"`
	Imported        int     `json:"imported"`
	Skipped         int     `json:"skipped"`
	Failed          int     `json:"failed"`
	Message         string  `json:"message"`
	CancelRequested bool    `json:"cancelRequested"`
	StartedAt       *string `json:"startedAt"`
	FinishedAt      *string `json:"finishedAt"`
	// Replaceable lists the skipped rows that match auto-hidden failed
	// links (Phase 3): the frontend offers to replace them.
	Replaceable []ReplaceLinkItem `json:"replaceable,omitempty"`
	// Failures carries the first failure reasons (row + reason) of the
	// finished job; Failed stays the exact total.
	Failures []ImportFailure `json:"failures,omitempty"`
	// SuspectedDuplicates: imported rows that are URL variants of
	// existing rows (G2 hint only, they were imported as usual).
	SuspectedDuplicates     []SuspectedDuplicate `json:"suspectedDuplicates,omitempty"`
	SuspectedDuplicateCount int                  `json:"suspectedDuplicateCount,omitempty"`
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
	Scanned int `json:"scanned"`
	// PendingSkipped counts pending submissions excluded from dedupe;
	// Message keeps the same number in prose for compatibility.
	PendingSkipped int               `json:"pendingSkipped"`
	Groups         int               `json:"groups"`
	Duplicates     int               `json:"duplicates"`
	Removed        int               `json:"removed"`
	Kept           int               `json:"kept"`
	Samples        []DedupeSampleDto `json:"samples"`
	Message        string            `json:"message"`
}

type DedupeSampleDto struct {
	URL    string   `json:"url"`
	Count  int      `json:"count"`
	Titles []string `json:"titles"`
}

type LinkQuery struct {
	ID int
	// IDs restricts to an explicit id set (share-box mint/view).
	// Combined with public=true it inherits the full public
	// visibility conditions, so it can never widen exposure.
	IDs           []int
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
	// StarredOnly restricts the query to starred links (the featured channel).
	// With public=true it is ANDed with the public visibility conditions, so
	// a starred link that is hidden, pending or in a web-invisible library
	// still does not appear.
	StarredOnly bool
	// HotOnly restricts the query to links with at least one counted click
	// and orders by click total (the public hot tab, ?hot=1). Same
	// visibility composition as StarredOnly.
	HotOnly bool
	// HotWeek is the last-7-days hot list (?hot=week): only links
	// clicked in the window (ClickDaily sum > 0), ordered by that sum.
	// Mutually exclusive with StarredOnly (featured wins) like HotOnly;
	// parsers set at most one of HotOnly/HotWeek.
	HotWeek bool
	// hotWeekStart/End pin the HotWeek window (Asia/Shanghai dates) so
	// the COUNT and the page query of one request share it — computing
	// it per query could straddle midnight and make total and items
	// disagree. Set once by ensureHotWeekWindow; empty = not yet set.
	hotWeekStart string
	hotWeekEnd   string
	// CheckStatus filters by probe status: an exact status value (ok/broken/...),
	// or the sentinels "failed" (broken set) and "unprobed" (never checked).
	CheckStatus string
	// ContentChanged restricts the admin list to rows flagged
	// 内容已变 by the content monitor. Ignored on the public query.
	ContentChanged bool
	// Sort is the public default ordering when no tab is selected:
	// "latest" | "hot" | "featured" (front_controls.go). Empty keeps
	// the catalogue SortOrder (admin lists never set it). Tab
	// selection (StarredOnly/HotOnly/HotWeek) wins over Sort.
	Sort     string
	Page     int
	PageSize int
}

// APIError is the unified error body: { "message": "..." }.
// Code is an optional machine-readable marker, omitted when empty, so a
// client can tell one class of error apart without matching message text
// (the public frontend uses it to spot invalid-URL 400s).
type APIError struct {
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
	// AttemptsLeft is set only on the second-step MFA wrong-code response:
	// how many more codes this challenge will accept.
	AttemptsLeft *int `json:"attemptsLeft,omitempty"`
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
	CreatedFull string `json:"createdFull"` // "2006-01-02 15:04"，列表时间格悬停显示
	Preview     string `json:"preview"`     // title of the first item, for humans scanning the list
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
	// AiRecog is the archived AI recognition result for this entry
	// (pending entries only in practice: deciding or manually editing
	// the entry clears it), restored by the review dialog on open so
	// the preview survives closing/refreshing. AiRecogStale means the
	// entry URL changed after recognition — the archive is shown as
	// expired and must not be adopted or used for edit prefill.
	AiRecog      *submissionRecognizeItem `json:"aiRecog,omitempty"`
	AiRecogAt    string                   `json:"aiRecogAt,omitempty"`
	AiRecogStale bool                     `json:"aiRecogStale,omitempty"`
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
	// Weekly failed-links digest (Phase 2): DigestEnabled is the switch, DigestCron
	// the schedule (default "0 9 * * 1", Monday 9:00), DigestLastSentAt the watermark
	// of the last fire time a digest was recorded for (nil = never sent), and
	// DigestLastDeliveredAt the fire time of the last digest that was actually
	// sent successfully (nil = none yet). The two differ when a send fails:
	// the watermark still advances (no retry), but the delivered time does
	// not — the admin console shows the delivered time, so a failed week
	// never looks delivered.
	DigestEnabled         bool
	DigestCron            string
	DigestLastSentAt      *time.Time
	DigestLastDeliveredAt *time.Time
	UpdatedAt             time.Time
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
	// Digest display fields (read-only: the frontend never sends them back).
	// digestLastSentAt is the internal watermark (last fire time claimed);
	// digestLastDeliveredAt is what the console shows as "上次推送" — the
	// last fire time whose digest was actually sent.
	DigestEnabled         bool   `json:"digestEnabled"`
	DigestCron            string `json:"digestCron"`
	DigestLastSentAt      string `json:"digestLastSentAt"`
	DigestLastDeliveredAt string `json:"digestLastDeliveredAt"`
	DigestNextRun         string `json:"digestNextRun"`
	// Matrix is the event × channel cross switches; CheckTemplate /
	// FeedbackTemplate are the per-event content templates (empty =
	// built-in default). The submission template is Template above.
	Matrix           notifyMatrix `json:"matrix"`
	CheckTemplate    string       `json:"checkTemplate"`
	FeedbackTemplate string       `json:"feedbackTemplate"`
}

// NotifyConfigRequest saves notification config; an empty password field means "keep unchanged".
type NotifyConfigRequest struct {
	DingEnabled   bool   `json:"dingEnabled"`
	DingWebhook   string `json:"dingWebhook"`
	DingSecret    string `json:"dingSecret"`
	MailEnabled   bool   `json:"mailEnabled"`
	SmtpHost      string `json:"smtpHost"`
	SmtpPort      int    `json:"smtpPort"`
	SmtpUser      string `json:"smtpUser"`
	SmtpPassword  string `json:"smtpPassword"`
	MailFrom      string `json:"mailFrom"`
	MailTo        string `json:"mailTo"`
	UseTLS        bool   `json:"useTls"`
	Template      string `json:"template"`
	DigestEnabled bool   `json:"digestEnabled"`
	DigestCron    string `json:"digestCron"`
	// Matrix/templates are pointers: omitted (older client) keeps the
	// current values instead of zeroing every cell off.
	Matrix           *notifyMatrix `json:"matrix"`
	CheckTemplate    *string       `json:"checkTemplate"`
	FeedbackTemplate *string       `json:"feedbackTemplate"`
}
