package helper

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

const DefaultPingInterval = 10 * time.Second

// PingInterval snapshots the setting once per request or WebSocket session.
// Both peers and all retry attempts use the same interval.
func PingInterval(c *gin.Context) time.Duration {
	const key = "relay_ping_interval"
	if value, ok := c.Get(key); ok {
		return value.(time.Duration)
	}
	common.OptionMapRWMutex.RLock()
	settings := operation_setting.GetGeneralSetting()
	enabled, seconds := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	common.OptionMapRWMutex.RUnlock()

	var interval time.Duration
	if enabled {
		interval = DefaultPingInterval
		if operation_setting.ValidPingInterval(seconds) {
			interval = time.Duration(seconds) * time.Second
		}
	}
	c.Set(key, interval)
	return interval
}

// IsImageRelay recognizes images by client protocol or endpoint.
func IsImageRelay(info *relaycommon.RelayInfo) bool {
	return info.RelayFormat == types.RelayFormatOpenAIImage ||
		info.RelayMode == relayconstant.RelayModeImagesGenerations ||
		info.RelayMode == relayconstant.RelayModeImagesEdits
}

// SSEPingInterval controls keepalive while preparing and sending a request.
// An image adaptor can return JSON even for stream=true, including on a retry.
// Only its response handler can commit the downstream to SSE.
func SSEPingInterval(c *gin.Context, info *relaycommon.RelayInfo) time.Duration {
	// Snapshot the setting at request start even when the first ping must wait.
	interval := ResponseSSEPingInterval(c, info)
	if interval > 0 && IsImageRelay(info) {
		return 0
	}
	return interval
}

// ResponseSSEPingInterval applies the downstream settings once the handler
// has selected SSE. IsStream alone can also describe an upstream-only stream.
func ResponseSSEPingInterval(c *gin.Context, info *relaycommon.RelayInfo) time.Duration {
	if info == nil || info.DisablePing || info.RelayFormat == types.RelayFormatOpenAIRealtime {
		return 0
	}
	if stream, ok := common.GetContextKeyType[bool](c, constant.ContextKeyIsStream); ok && !stream {
		return 0
	}
	if info.RelayFormat == types.RelayFormatOpenAIAudio {
		channelType := common.GetContextKeyInt(c, constant.ContextKeyChannelType)
		if info.RelayMode != relayconstant.RelayModeAudioSpeech || channelType == constant.ChannelTypeVolcEngine || channelType == constant.ChannelTypeMiniMax {
			return 0
		}
	}
	interval := PingInterval(c)
	if info.RelayFormat == types.RelayFormatGemini {
		// Native and passthrough attempts have no conversion step, even if
		// the response adaptor later sets FinalRequestRelayFormat.
		if len(info.RequestConversionChain) < 2 || info.GetFinalRequestRelayFormat() == types.RelayFormatGemini {
			return 0
		}
	}
	return interval
}

// A single writer spans preparation, retries and streaming. It sits below
// reply filters so buffered or dropped events do not postpone a heartbeat.
type streamKeepAliveWriter struct {
	gin.ResponseWriter
	mutex       sync.Mutex
	header      http.Header
	lastWrite   time.Time
	inEvent     bool
	lineEnd     bool
	cancel      context.CancelFunc
	done        chan struct{}
	pingContext *gin.Context
	pingErr     error // read after done
}

func (w *streamKeepAliveWriter) stop() {
	w.cancel()
	<-w.done
}

func (w *streamKeepAliveWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Header returns the handler's working copy. The heartbeat may commit the
// original SSE headers concurrently, including while an adaptor copies headers.
func (w *streamKeepAliveWriter) Header() http.Header { return w.header }

func (w *streamKeepAliveWriter) publishHeaders() {
	if w.ResponseWriter.Written() {
		return
	}
	if !strings.HasPrefix(w.header.Get("Content-Type"), "text/event-stream") {
		w.cancel()
	}
	dst := w.ResponseWriter.Header()
	clear(dst)
	maps.Copy(dst, w.header.Clone())
}

// Track the blank line delimiting an SSE event, including when CRLF or the
// two newlines are split across writes. Only the last three bytes matter.
func (w *streamKeepAliveWriter) recordWrite(data []byte, err error) {
	if err != nil {
		w.cancel()
		return
	}
	if len(data) == 0 {
		return
	}
	w.lastWrite = time.Now()
	for _, b := range data[max(0, len(data)-3):] {
		w.inEvent = true
		if b != '\r' {
			w.inEvent = !(w.lineEnd && b == '\n')
			w.lineEnd = b == '\n'
		}
	}
}

func (w *streamKeepAliveWriter) Write(data []byte) (int, error) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	w.publishHeaders()
	n, err := w.ResponseWriter.Write(data)
	w.recordWrite(data[:n], err)
	return n, err
}

func (w *streamKeepAliveWriter) WriteString(data string) (int, error) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	w.publishHeaders()
	n, err := w.ResponseWriter.WriteString(data)
	w.recordWrite(common.StringToByteSlice(data[:n]), err)
	return n, err
}

func (w *streamKeepAliveWriter) WriteHeader(status int) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	if status > 0 {
		if status != http.StatusOK {
			w.cancel()
		}
		w.publishHeaders()
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *streamKeepAliveWriter) WriteHeaderNow() {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	w.publishHeaders()
	w.ResponseWriter.WriteHeaderNow()
}

func (w *streamKeepAliveWriter) Flush() {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	w.publishHeaders()
	w.ResponseWriter.Flush()
}

func (w *streamKeepAliveWriter) FlushError() error {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	return flushError(w.ResponseWriter)
}

func (w *streamKeepAliveWriter) Status() int {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	return w.ResponseWriter.Status()
}

func (w *streamKeepAliveWriter) Size() int {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	return w.ResponseWriter.Size()
}

func (w *streamKeepAliveWriter) Written() bool {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	return w.ResponseWriter.Written()
}

// StartStreamKeepAlive starts at most one heartbeat per downstream stream.
// Nested upstream requests must not stop the outer request's heartbeat.
func StartStreamKeepAlive(c *gin.Context, interval time.Duration) func() {
	if previous := keepAliveWriter(c); previous != nil {
		select {
		case <-previous.done:
			if previous.pingErr != nil {
				return func() {}
			}
			if c.Writer == gin.ResponseWriter(previous) {
				c.Writer = previous.ResponseWriter
			}
		default:
			return func() {}
		}
	}
	if requestContextDone(c) {
		return func() {}
	}
	if interval <= 0 {
		interval = DefaultPingInterval
	}
	SetEventStreamHeaders(c)
	ctx, cancel := context.WithCancel(c.Request.Context())
	pingContext := c.Copy()
	pingContext.Writer = c.Writer
	w := &streamKeepAliveWriter{
		ResponseWriter: c.Writer, header: c.Writer.Header().Clone(), lastWrite: time.Now(),
		cancel: cancel, done: make(chan struct{}), pingContext: pingContext,
	}
	c.Writer = w
	go w.keepAlive(ctx, interval)
	return w.stop
}

func keepAliveWriter(c *gin.Context) *streamKeepAliveWriter {
	var writer http.ResponseWriter = c.Writer
	for writer != nil {
		if keepAlive, ok := writer.(*streamKeepAliveWriter); ok {
			return keepAlive
		}
		unwrapper, ok := writer.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil
		}
		writer = unwrapper.Unwrap()
	}
	return nil
}

func (w *streamKeepAliveWriter) keepAlive(ctx context.Context, interval time.Duration) {
	defer close(w.done)
	defer w.cancel()
	defer func() {
		if recovered := recover(); recovered != nil {
			w.pingErr = fmt.Errorf("SSE ping panic: %v", recovered)
		}
		if w.pingErr != nil {
			logger.LogDebug(w.pingContext, "SSE ping failed: %v", w.pingErr)
		}
	}()
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			delay, err := w.pingIfIdle(ctx, interval)
			if err != nil {
				w.pingErr = err
				return
			}
			timer.Reset(delay)
		}
	}
}

func (w *streamKeepAliveWriter) pingIfIdle(ctx context.Context, interval time.Duration) (time.Duration, error) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	if ctx.Err() != nil || w.inEvent {
		return interval, nil
	}
	if remaining := interval - time.Since(w.lastWrite); remaining > 0 {
		return remaining, nil
	}
	err := PingData(w.pingContext)
	w.lastWrite = time.Now()
	return interval, err
}
