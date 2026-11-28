// http_flv.go 对应 Python 版本 dualstream-flv.py 中的 flv_server_handle：
// 通过 HTTP 把缓冲区里的帧实时封装成 FLV 流下发给播放器。
//
// 路由使用 gin 框架，形如：
//
//	GET /play0.flv        普通模式：从主流的最近一个关键帧开始播放
//	GET /dual/play0.flv   双流模式：主流最新帧不是关键帧时，先用辅助流的关键帧快速起播
//
// 真正下发 FLV 数据时会把连接从 net/http 中「劫持」出来，
// 直接向 TCP 连接写裸字节，并设置较大的发送缓冲区。

package server

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/zhoukunpeng504/DUALSTREAM-HTTPFLV/internal/flv"
	"github.com/zhoukunpeng504/DUALSTREAM-HTTPFLV/internal/session"
)

const (
	// maxStreamIndex 与 RTMP 预置流名 chan0 ~ chan10 保持一致。
	maxStreamIndex = 10
	// sendBufferSize 是下发 FLV 时使用的 socket 发送缓冲区大小。
	sendBufferSize = 32 * 1024 * 1024
	// readHeaderTimeout 是读取 HTTP 请求头的超时时间，对应 Python 的 gevent.Timeout(2)。
	readHeaderTimeout = 2 * time.Second
	// noDataTimeout 是超过该时长未取到新数据即结束播放。
	noDataTimeout = 10 * time.Second
	// frameRetryTimes 是单帧的最大重试次数。
	frameRetryTimes = 50
	// frameRetryInterval 是每次重试之间的等待时间。
	frameRetryInterval = 2 * time.Millisecond
)

// httpOKHeader 是回给播放器的 HTTP 响应头。
var httpOKHeader = []byte(
	"HTTP/1.1 200 OK\r\n" +
		"Access-Control-Allow-Methods: GET, OPTIONS\r\n" +
		"Access-Control-Allow-Origin: *\r\n" +
		"Content-Type: video/x-flv\r\n" +
		"\r\n")

// FLVServer 是 HTTP-FLV 分发服务。
type FLVServer struct {
	Host string
	Port int
	RTMP *RTMPServer // 帧数据来源
}

// NewFLVServer 创建 HTTP-FLV 分发服务。
func NewFLVServer(rtmpServer *RTMPServer, host string, port int) *FLVServer {
	return &FLVServer{Host: host, Port: port, RTMP: rtmpServer}
}

// Router 构建 gin 路由。
//
// 路由是用循环批量注册的：对每个通道号分别注册普通模式与双流模式两条路由，
// 处理函数由 playHandler 这个「返回处理函数的函数」生成。
func (f *FLVServer) Router() *gin.Engine {
	gin.SetMode(gin.ReleaseMode)

	// 只使用 Recovery 中间件：访问日志由业务自己按 Python 版本的格式打印。
	engine := gin.New()
	engine.Use(gin.Recovery())

	for index := 0; index <= maxStreamIndex; index++ {
		engine.GET(fmt.Sprintf("/play%d.flv", index), f.playHandler(index, false))
		engine.GET(fmt.Sprintf("/dual/play%d.flv", index), f.playHandler(index, true))
	}

	engine.NoRoute(func(c *gin.Context) {
		printToLogger("error! unknown path", c.Request.URL.Path)
		c.Status(http.StatusNotFound)
	})
	return engine
}

// ListenAndServe 启动 HTTP-FLV 服务并阻塞运行。
func (f *FLVServer) ListenAndServe() error {
	server := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", f.Host, f.Port),
		Handler:           f.Router(),
		ReadHeaderTimeout: readHeaderTimeout,
	}

	printToLogger("FLV listening on", fmt.Sprintf("%s:%d", f.Host, f.Port))
	return server.ListenAndServe()
}

// playHandler 生成某个通道、某种模式下的播放处理函数。
func (f *FLVServer) playHandler(streamIndex int, dualMode bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		mainBuffer := f.RTMP.Buffer(fmt.Sprintf("chan%d", streamIndex))
		meta := mainBuffer.Meta()
		if len(meta.SPS) == 0 || len(meta.PPS) == 0 {
			c.String(http.StatusServiceUnavailable, "stream not ready\n")
			return
		}
		if _, err := mainBuffer.LastItem(); err != nil {
			c.String(http.StatusServiceUnavailable, "stream not ready\n")
			return
		}

		printToLogger("connected", os.Getpid(), c.Request.RemoteAddr,
			unixSeconds(time.Now()))
		printToLogger(c.Request.Header, c.Request.URL.Path)
		printToLogger("request.path", c.Request.URL.Path)

		conn, err := hijack(c)
		if err != nil {
			printToLogger("error! hijack connection failed !", err)
			return
		}
		defer conn.Close()

		// 放大发送缓冲区，避免推流抖动时写阻塞
		if tcpConn, ok := conn.(*net.TCPConn); ok {
			_ = tcpConn.SetWriteBuffer(sendBufferSize)
		}

		if _, err := conn.Write(httpOKHeader); err != nil {
			printToLogger("error! send http header", err)
			return
		}
		printToLogger("send http header", unixSeconds(time.Now()))

		f.streamFLV(conn, streamIndex, dualMode)
		printToLogger("end.....")
	}
}

// hijack 把连接从 net/http 中接管过来，之后由业务代码自行读写。
func hijack(c *gin.Context) (net.Conn, error) {
	hijacker, ok := c.Writer.(http.Hijacker)
	if !ok {
		return nil, fmt.Errorf("当前 ResponseWriter 不支持 Hijack")
	}

	conn, _, err := hijacker.Hijack()
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// streamFLV 是下发 FLV 流的核心循环。
//
// 处理流程：选定主流或辅助流的最近关键帧，以对应的 AVC 序列头起播；
// 如果从辅助流起播，则在主流的下一个关键帧前发送主流 AVC 序列头，
// 之后固定下发主流帧。这样无需改写 CABAC 编码的 slice 数据。
func (f *FLVServer) streamFLV(w io.Writer, streamIndex int, dualMode bool) {
	mainKey := fmt.Sprintf("chan%d", streamIndex)
	auxiliaryKey := fmt.Sprintf("chan%d-auxiliary", streamIndex)

	mainBuffer, auxBuffer := f.RTMP.Buffer(mainKey), f.RTMP.Buffer(auxiliaryKey)
	if mainBuffer == nil || auxBuffer == nil {
		printToLogger("error! unknown stream key", mainKey)
		return
	}

	// ---------- 1. 解码参数 ----------
	meta := mainBuffer.Meta()
	if len(meta.SPS) == 0 || len(meta.PPS) == 0 {
		printToLogger("error! sps/pps is empty, stream not ready:", mainKey)
		return
	}
	printToLogger("pps len", len(meta.PPS), "sps len", len(meta.SPS),
		"width", meta.Width, "height", meta.Height)
	printToLogger("time_base", "1/1000")

	auxMeta := auxBuffer.Meta()
	auxReady := dualMode && len(auxMeta.SPS) > 0 && len(auxMeta.PPS) > 0 &&
		auxMeta.Width == meta.Width && auxMeta.Height == meta.Height &&
		auxMeta.NALLengthSize == meta.NALLengthSize
	if dualMode && !auxReady {
		printToLogger("auxiliary stream not ready or incompatible; use main stream")
	}

	// ---------- 2. 选定起播位置 ----------
	mainLastFrame, err := mainBuffer.LastItem()
	if err != nil {
		printToLogger(err)
		return
	}

	// 辅助流尚未就绪时，双流 URL 自动退回普通模式。
	useAux, currentVCounter := choosePlayStart(auxReady,
		mainLastFrame, mainBuffer, auxBuffer)

	// ---------- 3. 下发 FLV 头 ----------
	initObj := flv.NewFlv(meta.Width, meta.Height)

	initialMeta := meta
	if useAux {
		initialMeta = auxMeta
	}
	initData, err := initObj.GetInitFLV([][]byte{initialMeta.SPS},
		[][]byte{initialMeta.PPS}, initialMeta.NALLengthSize)
	if err != nil {
		printToLogger("error! get_init_flv", err)
		return
	} else if _, err := w.Write(initData); err != nil {
		printToLogger("error! get_init_flv", err)
		return
	}

	// ---------- 4. 逐帧下发 ----------
	lastDataTime := time.Now()
	printToLogger("last_data_time", unixSeconds(lastDataTime))

	findFirstKey := false // 是否已经遇到主流的第一个关键帧
	mainHeaderSent := !useAux

	var auxFrame *session.VideoFrame // 本轮使用的辅助流帧（未启用辅助流时为 nil）
	var mainFrame *session.VideoFrame

	for {
		// 超过 10s 没有取到新数据就结束
		if time.Since(lastDataTime) > noDataTimeout {
			printToLogger("last data time > 10 s  end .....", unixSeconds(lastDataTime))
			break
		}

		// 		printToLogger("try get current_v_counter", currentVCounter)

		// 取帧：最多重试 50 次，每次间隔 2ms。
		fetched := fetchFrames(fetchParams{
			mainBuffer:     mainBuffer,
			auxBuffer:      auxBuffer,
			counter:        currentVCounter,
			useAux:         useAux,
			lastDataTime:   lastDataTime,
			currentAuxHint: auxFrame,
		})

		if !fetched.ok {
			// 没取到新帧，不要把上一帧重复发一遍，
			// 也不要刷新 lastDataTime，否则 10s 超时永远不会触发。
			// 辅助流帧可能已经被更新（与 Python 的变量残留行为一致）
			auxFrame = fetched.aux
			continue
		}

		auxFrame, mainFrame = fetched.aux, fetched.main
		useAux = fetched.useAux
		currentVCounter++

		// ---------- 核心处理流程 ----------
		lastDataTime = time.Now()

		// 主流出现第一个关键帧之前先播辅助流，之后固定播主流
		if !findFirstKey && mainFrame.IsKeyframe {
			findFirstKey = true
		}

		// 两路独立编码时，直接改写 slice header 会破坏 CABAC 的字节对齐。
		// 在主流关键帧前发送新的 AVC 序列头，让解码器按主流参数集初始化。
		selected := auxFrame
		if findFirstKey {
			selected = mainFrame
			if !mainHeaderSent {
				header, err := initObj.GetAVCSequenceHeader([][]byte{meta.SPS},
					[][]byte{meta.PPS}, meta.NALLengthSize, uint32(mainFrame.PTS))
				if err != nil {
					printToLogger("error! build main AVC sequence header", err)
					break
				}
				if _, err := w.Write(header); err != nil {
					printToLogger("error! write main AVC sequence header", err)
					break
				}
				mainHeaderSent = true
			}
		}
		if selected == nil {
			continue
		}
		if _, err := w.Write(initObj.GetVideo(uint32(selected.PTS),
			selected.AVCCData, selected.IsKeyframe)); err != nil {
			printToLogger("sock.sendall error", err)
			break
		}
	}
}

// choosePlayStart 计算起播位置，返回 (是否使用辅助流, 起播的帧序号)。
//
//   - 普通模式：始终从主流最近的关键帧开始；
//   - 双流模式：主流最新帧已经是关键帧时同上；否则改用辅助流最近的关键帧，
//     等待主流下一个关键帧到来后再切回主流。
func choosePlayStart(dualMode bool, mainLastFrame session.VideoFrame,
	mainBuffer, auxBuffer *Buffer) (useAux bool, counter int) {

	if dualMode && !mainLastFrame.IsKeyframe && auxBuffer.LastKeyframeCursor() > 0 {
		counter = auxBuffer.LastKeyframeCursor()
		printToLogger("DUALMODE [main_last_frame]", mainLastFrame.PTS,
			"is not keyframe, use aux keyframe", counter)
		return true, counter
	}

	counter = mainBuffer.LastKeyframeCursor()
	if dualMode {
		printToLogger("DUALMODE main_last_frame", mainLastFrame.PTS,
			"is keyframe, use it!!!", counter)
	} else {
		printToLogger("OLDMODE main_last_frame", mainLastFrame.PTS,
			"is keyframe, use it!!!", counter)
	}
	return false, counter
}

// fetchParams 是 fetchFrames 的入参。
type fetchParams struct {
	mainBuffer     *Buffer
	auxBuffer      *Buffer
	counter        int                 // 要取的帧序号
	useAux         bool                // 当前是否处于辅助流模式
	lastDataTime   time.Time           // 仅用于打印日志，与 Python 版本对齐
	currentAuxHint *session.VideoFrame // 上一轮的辅助流帧，取帧失败时原样返回
}

// fetchResult 是 fetchFrames 的返回结果。
type fetchResult struct {
	ok     bool                // 是否成功取到主流帧
	main   *session.VideoFrame // 主流帧
	aux    *session.VideoFrame // 辅助流帧（未启用辅助流时为 nil）
	useAux bool                // 取帧后是否仍处于辅助流模式
}

// fetchFrames 尝试取出指定序号的帧，最多重试 50 次，每次间隔 2ms。
//
// 一旦取到的主流帧是关键帧，就说明主流已经可以独立解码，辅助流模式自动关闭。
func fetchFrames(p fetchParams) fetchResult {
	result := fetchResult{aux: p.currentAuxHint, useAux: p.useAux}
	// 	timestamp := unixSeconds(p.lastDataTime)

	for i := 0; i < frameRetryTimes; i++ {
		if result.useAux {
			auxFrame, ok := p.auxBuffer.Get(p.counter)
			if !ok {
				// 				printToLogger("error! except", fmt.Sprintf("aux frame %d not found", p.counter))
				time.Sleep(frameRetryInterval)
				continue
			}
			result.aux = &auxFrame
			// 			printToLogger("AUX BUFFER", timestamp, p.counter,
			// 				len(auxFrame.AVCCData), auxFrame.IsKeyframe)
		} else {
			result.aux = nil
			// 			printToLogger("AUX BUFFER", timestamp, p.counter, "NONE.....")
		}

		mainFrame, ok := p.mainBuffer.Get(p.counter)
		if !ok {
			// 			printToLogger("error! except", fmt.Sprintf("main frame %d not found", p.counter))
			time.Sleep(frameRetryInterval)
			continue
		}
		// 		printToLogger("MAIN BUFFER", timestamp, p.counter,
		// 			len(mainFrame.AVCCData), mainFrame.IsKeyframe)

		if mainFrame.IsKeyframe {
			result.useAux = false
		}

		result.main = &mainFrame
		result.ok = true
		return result
	}
	return result
}
