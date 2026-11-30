package downloader

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/execution"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/platform/filesystem"
	"github.com/inipew/goultroid/internal/plugin"
	"github.com/inipew/goultroid/internal/presentation/selfinline"
	"github.com/inipew/goultroid/internal/services/download"
	"github.com/inipew/goultroid/internal/services/mediaregistry"
	"github.com/inipew/goultroid/internal/services/storage"
	"github.com/inipew/goultroid/internal/settings"
	"github.com/inipew/goultroid/internal/tasks"
)

const downloaderExecutionTimeout = 10 * time.Minute

var downloaderTaskSequence atomic.Uint64

// Plugin provides media download capabilities for Telegram media and external URLs.
type Plugin struct {
	registry             *download.Registry
	storage              storage.Storage
	mediaRegistry        *mediaregistry.Registry
	files                *filesystem.Scope
	tasks                tasks.Client
	renderer             selfinline.Renderer
	settings             *settings.Service
	logger               logging.Logger
	cookieSink           cookieIngestionSink
	cookieStore          *youtubeCookieStore
	removeCookieSnapshot func(string) error
}

// New creates a new downloader Plugin instance with optional dependencies.
func New(deps ...any) *Plugin {
	p := &Plugin{}
	for _, dep := range deps {
		switch v := dep.(type) {
		case *download.Registry:
			p.registry = v
		case storage.Storage:
			p.storage = v
		case *mediaregistry.Registry:
			p.mediaRegistry = v
		case tasks.Client:
			p.tasks = v
		}
	}
	return p
}

// SetRegistry sets the download registry.
func (p *Plugin) SetRegistry(reg *download.Registry) {
	p.registry = reg
}

// SetStorage sets the storage manager.
func (p *Plugin) SetStorage(store storage.Storage) {
	p.storage = store
}

// SetTaskClient sets the scoped TaskEngine client used for download continuations.
func (p *Plugin) SetTaskClient(client tasks.Client) {
	p.tasks = client
}

// SetSettingsService binds the canonical settings authority used only for
// per-user locale resolution. Downloader does not retain a second locale map.
func (p *Plugin) SetSettingsService(service *settings.Service) {
	p.settings = service
}

// SetLogger injects the structured logger used for probe observability.
// If not set or nil, a no-op logger is used.
func (p *Plugin) SetLogger(logger logging.Logger) {
	if p == nil {
		return
	}
	if logger == nil {
		p.logger = logging.Nop()
		return
	}
	p.logger = logger
}

// getLogger returns the plugin logger, falling back to a no-op logger.
func (p *Plugin) getLogger() logging.Logger {
	if p != nil && p.logger != nil {
		return p.logger
	}
	return logging.Nop()
}

// SetSelfInlineRenderer injects the canonical userbot -> own Assistant inline
// bridge. The renderer is capability-gated by application composition.
func (p *Plugin) SetSelfInlineRenderer(renderer selfinline.Renderer) {
	if p != nil {
		p.renderer = renderer
	}
}

// InitPlugin initializes the plugin using capability-gated runtime services.
func (p *Plugin) InitPlugin(pctx plugin.PluginContext) error {
	files, err := pctx.Files()
	if err != nil {
		return fmt.Errorf("initialize downloader filesystem scope: %w", err)
	}
	p.files = files
	cookieStore := newYouTubeCookieStore(files, os.Getenv)
	p.cookieSink = cookieStore
	p.cookieStore = cookieStore
	p.cleanupStaleCookieSnapshots()
	client, err := pctx.TaskClient()
	if err != nil {
		return fmt.Errorf("initialize downloader task client: %w", err)
	}
	p.tasks = client
	return nil
}

// Name returns the plugin identifier.
func (p *Plugin) Name() string {
	return "downloader"
}

// Init initializes the plugin.
func (p *Plugin) Init() error {
	if p.registry == nil {
		p.registry = download.NewRegistry(
			download.NewExtractorProvider(nil, 500*1024*1024),
			download.NewDirectHTTPProvider(5*time.Minute, 500*1024*1024),
		)
	}
	if p.storage == nil {
		fs, err := storage.NewFileStorage(filepath.Join("data", "downloads"), 5*1024*1024*1024)
		if err == nil {
			p.storage = fs
		}
	}
	return nil
}

// Commands returns the list of commands provided by this plugin.
func (p *Plugin) Commands() []core.Command {
	return []core.Command{
		{
			Name:        "download",
			Aliases:     []string{"dl"},
			Description: "Download media from replied message or URL",
			Usage:       ".download [url] (or reply to media)",
			Category:    "Media",
			Permission:  core.PermissionSudo,
			ReplyOnly:   false,
			Cooldown:    3 * time.Second,
			Timeout:     downloaderExecutionTimeout,
			// The interactive command only performs planning and admission.
			// Resource ownership belongs to the continuation task that performs I/O.
			Handler: p.handleDownload,
		},
		{
			Name:        "yt",
			Description: "Search YouTube or download a YouTube URL",
			Usage:       ".yt <query|youtube-url>",
			Category:    "Media",
			Permission:  core.PermissionSudo,
			ReplyOnly:   false,
			Cooldown:    3 * time.Second,
			Timeout:     downloaderExecutionTimeout,
			Handler:     p.handleYouTubeCommand,
		},
		{
			Name:        "ytcookies",
			Description: "Upload or manage YouTube cookies in Saved Messages (Owner Only)",
			Usage:       ".ytcookies [set|status|delete] (Saved Messages only)",
			Category:    "Media",
			Permission:  core.PermissionOwner,
			PrivateOnly: true,
			Cooldown:    3 * time.Second,
			Timeout:     youtubeCookiesTimeout,
			Surfaces:    execution.SurfaceUserbot,
			Handler:     p.handleYouTubeCookiesCommand,
		},
	}
}

func (p *Plugin) nextTaskID(kind string) tasks.TaskID {
	return tasks.TaskID(fmt.Sprintf(
		"downloader:%s:%d:%d",
		kind,
		time.Now().UnixNano(),
		downloaderTaskSequence.Add(1),
	))
}

func detachDownloadContext(ctx *core.Context) *core.Context {
	if ctx == nil {
		return nil
	}
	cp := *ctx
	// The continuation receives its TaskEngine context immediately before use.
	// Drop command-only references so the queued closure does not retain the
	// entire invocation graph after admission.
	cp.Ctx = nil
	cp.Args = nil
	cp.RawArgs = ""
	cp.Album = nil
	cp.Chat = nil
	cp.Sender = nil
	cp.Perms = nil
	cp.Principal = nil
	cp.Resolver = nil
	cp.Localizer = nil
	cp.EventBus = nil
	cp.DelayedActions = nil
	return &cp
}

func (p *Plugin) submitContinuation(
	admissionCtx context.Context,
	kind string,
	input []byte,
	resources []tasks.ResourceRequirement,
	handler func(context.Context) error,
) error {
	if p.tasks == nil {
		return fmt.Errorf("%w: downloader TaskEngine client is not configured", core.ErrUnavailable)
	}
	if admissionCtx == nil {
		admissionCtx = context.Background()
	}
	resources = append([]tasks.ResourceRequirement(nil), resources...)
	input = append([]byte(nil), input...)

	_, err := p.tasks.Submit(admissionCtx, tasks.WorkSpec{
		ID:               p.nextTaskID(kind),
		QuotaOwner:       tasks.OwnerID("plugin:downloader"),
		Pool:             tasks.PoolID("download"),
		Class:            tasks.PriorityNormal,
		ExecutionTimeout: downloaderExecutionTimeout,
		Input:            input,
		Resources:        resources,
		Handler: func(taskCtx context.Context) error {
			// TaskEngine publishes spec.Resources into taskCtx only after the
			// corresponding resource grant is owned.
			return handler(taskCtx)
		},
	})
	if err != nil {
		return fmt.Errorf("submit %s download task: %w", kind, err)
	}
	return nil
}

func (p *Plugin) ensureRegistry() {
	if p.registry == nil {
		_ = p.Init()
	}
}

func (p *Plugin) urlResources(rawURL string) []tasks.ResourceRequirement {
	resources := []tasks.ResourceRequirement{{Name: "download", Amount: 1}}
	p.ensureRegistry()
	if p.registry != nil {
		if provider := p.registry.Resolve(rawURL); provider != nil && provider.Name() == "extractor" {
			resources = append(resources, tasks.ResourceRequirement{Name: "process", Amount: 1})
		}
	}
	return resources
}

func (p *Plugin) handleDownload(ctx *core.Context) error {
	// 1. Check if a URL was provided as an argument.
	if targetURL := strings.TrimSpace(strings.Join(ctx.Args, " ")); targetURL != "" {
		return p.handleURLDownload(ctx, targetURL)
	}

	// 2. Otherwise, check for media in replied or current message.
	var targetMedia *core.MediaInfo
	var mediaSize int64

	if ctx.Message != nil && ctx.Message.Media != nil && ctx.Message.Media.Location != nil {
		targetMedia = ctx.Message.Media
		mediaSize = targetMedia.Size
	} else {
		reply, err := ctx.GetReply()
		if err != nil {
			return fmt.Errorf("resolve replied message: %w", err)
		}
		if reply != nil {
			if reply.Media != nil && reply.Media.Location != nil {
				targetMedia = reply.Media
				mediaSize = targetMedia.Size
			} else if urls := reply.URLs(); len(urls) > 0 {
				return p.handleURLDownload(ctx, urls[0])
			}
		}
	}

	if targetMedia == nil {
		return ctx.Status("<b>No media or URL found!</b> Reply to a media message or provide a valid download URL.")
	}
	if p.tasks == nil {
		return fmt.Errorf("%w: downloader TaskEngine client is not configured", core.ErrUnavailable)
	}

	saveDir := filepath.Join("data", "downloads")
	if p.storage != nil && p.storage.BasePath() != "" {
		saveDir = p.storage.BasePath()
	}
	if mediaSize > 0 {
		if err := core.ValidateMediaSize(mediaSize, core.DefaultMaxDownloadSize); err != nil {
			return ctx.Status(fmt.Sprintf("<b>Media too large!</b> File size (%s) exceeds download limit (500MB).", formatBytes(mediaSize)))
		}
	}

	requiredSpace := mediaSize
	if requiredSpace <= 0 {
		requiredSpace = 50 * 1024 * 1024
	}
	if err := core.CheckDiskSpace(saveDir, requiredSpace); err != nil {
		return ctx.Error("<b>Insufficient disk space</b> on host machine to complete download.")
	}

	if err := ctx.Progress("Downloading media..."); err != nil {
		return err
	}

	uiCtx := ctx.WithMedia(targetMedia)
	uiCtx = detachDownloadContext(uiCtx)
	resources := []tasks.ResourceRequirement{{Name: "download", Amount: 1}}
	input := []byte(fmt.Sprintf("%s\x00%d", saveDir, mediaSize))
	return p.submitContinuation(ctx.Ctx, "media", input, resources, func(taskCtx context.Context) error {
		return p.executeMediaDownload(taskCtx, uiCtx, saveDir, mediaSize)
	})
}

func (p *Plugin) createDownloadWorkspace() (string, func(), error) {
	if p == nil || p.files == nil {
		return "", nil, fmt.Errorf("downloader: filesystem temp capability unavailable")
	}
	dir, err := p.files.CreateTempDir("goultroid-download-*")
	if err != nil {
		return "", nil, err
	}
	return dir, func() { _ = p.files.RemoveTempDir(dir) }, nil
}

func (p *Plugin) executeMediaDownload(taskCtx context.Context, ctx *core.Context, _ string, _ int64) error {
	if ctx == nil {
		return fmt.Errorf("downloader: media context is nil")
	}
	if taskCtx != nil {
		ctx = ctx.WithContext(taskCtx)
	} else {
		taskCtx = ctx.Ctx
	}
	if taskCtx == nil {
		taskCtx = context.Background()
		ctx = ctx.WithContext(taskCtx)
	}

	workspace, cleanup, err := p.createDownloadWorkspace()
	if err != nil {
		return ctx.Fail(err, downloaderUserMessage(p.contextLocale(ctx), err))
	}
	defer cleanup()

	start := time.Now()
	filePath, err := ctx.DownloadMedia(workspace)
	if err != nil {
		return ctx.Fail(err, downloaderUserMessage(p.contextLocale(ctx), err))
	}

	targetStore := p.storage
	if targetStore == nil {
		targetStore = storage.NewMemoryStorage()
	}

	f, err := os.Open(filePath)
	if err != nil {
		return ctx.Fail(err, downloaderUserMessage(p.contextLocale(ctx), err))
	}
	defer f.Close()

	meta := storage.Metadata{Name: filepath.Base(filePath)}
	if ctx.Message != nil && ctx.Message.Media != nil {
		media := ctx.Message.Media
		if strings.TrimSpace(media.FileName) != "" {
			meta.Name = media.FileName
		}
		meta.MIME = media.MimeType
		meta.Duration = time.Duration(media.Duration) * time.Second
		meta.Width = media.Width
		meta.Height = media.Height
	}
	asset, err := targetStore.Put(taskCtx, f, meta)
	if err != nil {
		return ctx.Fail(err, downloaderUserMessage(p.contextLocale(ctx), err))
	}
	if err := p.registerRetainedAsset(taskCtx, targetStore, asset, downloaderTelegramProducer); err != nil {
		return ctx.Fail(err, downloaderUserMessage(p.contextLocale(ctx), err))
	}

	duration := time.Since(start)
	sizeStr := formatBytes(asset.Size)

	var speedStr string
	if duration.Seconds() > 0 && asset.Size > 0 {
		mbps := (float64(asset.Size) / 1024 / 1024) / duration.Seconds()
		speedStr = fmt.Sprintf("%.2f MB/s", mbps)
	} else {
		speedStr = "fast"
	}

	text := fmt.Sprintf(
		"📥 <b>Download Complete!</b>\n\n"+
			"📁 <b>File:</b> <code>%s</code>\n"+
			"📦 <b>Size:</b> <code>%s</code>\n"+
			"⏱️ <b>Time:</b> <code>%.2fs</code> (%s)\n"+
			"📍 <b>Saved to:</b> <code>%s</code>",
		core.EscapeHTML(asset.Name),
		sizeStr,
		duration.Seconds(),
		speedStr,
		core.EscapeHTML(asset.Path),
	)

	return ctx.Edit(text)
}

func (p *Plugin) openInteractiveURLDownload(ctx *core.Context, normalizedURL string) (bool, error) {
	if ctx == nil || ctx.PeerID == nil {
		return true, core.ErrInvalidArgs
	}
	if p == nil || p.renderer == nil {
		return false, nil
	}
	request := selfinline.Request{
		Peer:     ctx.PeerID,
		Query:    "dl " + normalizedURL,
		ResultID: "downloader",
	}
	if ctx.Message != nil {
		request.ReplyToID = ctx.Message.ReplyToID
		request.TopicID = ctx.Message.TopicID
	}
	if _, err := p.renderer.Render(ctx.Ctx, request); err != nil {
		if selfinline.FallbackSafe(err) {
			return false, nil
		}
		return true, ctx.Status("Interactive downloader delivery could not be confirmed. Please retry the command.")
	}
	if ctx.Message != nil && ctx.Message.ID > 0 {
		_ = ctx.Messages().Delete()
	}
	return true, nil
}

func (p *Plugin) handleURLDownload(ctx *core.Context, rawURL string) error {
	if ctx == nil {
		return core.ErrInvalidArgs
	}
	locale := p.contextLocale(ctx)
	normalized, err := normalizeInteractiveURL(rawURL)
	if err != nil {
		_ = ctx.Status(downloaderUserMessage(locale, err))
		return err
	}
	p.ensureRegistry()
	if p.registry == nil {
		err := fmt.Errorf("%w: downloader registry unavailable", core.ErrUnavailable)
		_ = ctx.Status(downloaderUserMessage(locale, err))
		return err
	}
	provider := p.registry.Resolve(normalized)
	if provider == nil {
		_ = ctx.Status(downloaderUserMessage(locale, download.ErrNoMatchingProvider))
		return download.ErrNoMatchingProvider
	}
	if handled, err := p.openInteractiveURLDownload(ctx, normalized); err != nil || handled {
		return err
	}
	return p.startNativeURLDownload(ctx, normalized, provider.Name())
}

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
