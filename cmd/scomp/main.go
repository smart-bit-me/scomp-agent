// scomp is the agent that runs on the developer's machine.
// It manages PTY sessions locally, connects outbound to scomp-server,
// and relays PTY traffic between local processes and remote browsers.
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	qrcode "github.com/skip2/go-qrcode"

	"github.com/smart-bit-me/scomp-agent/internal/auth"
	"github.com/smart-bit-me/scomp-agent/internal/sessions"
	"github.com/smart-bit-me/scomp-agent/internal/stream"
	"github.com/smart-bit-me/scomp-agent/protocol"
)

// lazySession is a discovered multiplexer session not yet attached.
// The PTY is created on-demand the first time a browser client connects,
// preventing any disruption to the existing terminal session at startup.
type lazySession struct {
	id       string
	cmd      string // display label shown in the browser (e.g. "tmux:mysession")
	created  time.Time
	mode     sessions.SessionMode
	activate func(cols, rows uint16) error
}

var version = "dev" // overridden by -ldflags at release build time

const (
	agentPingInterval = 30 * time.Second
	agentWriteTimeout = 10 * time.Second
	// agentReadTimeout matches the relay's read deadline. The relay pings
	// every 30 s, so a healthy connection always delivers a frame well within
	// this window; a half-open one is torn down instead of lingering until
	// the TCP stack gives up.
	agentReadTimeout = 90 * time.Second
)

func main() {
	args := os.Args[1:]
	persist := len(args) > 0 && args[0] == "persist"
	if persist {
		args = args[1:]
	}
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: scomp [flags]\n       scomp persist [flags]\n\nCreate or update a systemd user service with persist.")
		flag.PrintDefaults()
	}
	serverURL := flag.String("server", "wss://link.scomp.me/agent", "scomp-server WebSocket URL")
	modeFlag := flag.String("mode", defaultModeFlag, "session mode: full | readonly | approved-only | fakeshell")
	hostnameFlag := flag.String("hostname", "", "hostname shown in the apps (default: the OS hostname; review-host in fakeshell mode)")
	noQR := flag.Bool("no-qr", false, "skip QR code, print URL only")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.CommandLine.Parse(args)
	if flag.NArg() != 0 {
		log.Fatalf("unexpected argument: %s", flag.Arg(0))
	}

	if *showVersion {
		fmt.Printf("scomp %s\n", version)
		os.Exit(0)
	}

	fake := *modeFlag == "fakeshell"
	var defaultMode sessions.SessionMode
	if !fake {
		var err error
		if defaultMode, err = parseSessionMode(*modeFlag); err != nil {
			log.Fatal(err)
		}
		// Refuse before touching any identity file.
		if !multiplexerSupported {
			log.Fatal("this scomp build supports only --mode fakeshell")
		}
	}

	if persist {
		if err := persistAgent(*serverURL, *modeFlag, *hostnameFlag); err != nil {
			log.Fatal(err)
		}
		return
	}

	log.Printf("scomp %s starting", version)

	configDir, err := agentConfigDir()
	if err != nil {
		log.Fatal(err)
	}
	if fake {
		// A separate identity: a fake host must never take over the UID and
		// key of a real agent run by the same user.
		configDir = filepath.Join(configDir, "fakeshell")
	}
	uid, err := auth.LoadOrCreateUID(configDir)
	if err != nil {
		log.Fatalf("uid: %v", err)
	}
	key, err := auth.LoadOrCreateKey(configDir)
	if err != nil {
		log.Fatalf("key: %v", err)
	}
	hostname := agentHostname(*hostnameFlag, fake)

	reg := sessions.New()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The fake branch is taken before any multiplexer code is constructed;
	// in a fakeshellonly build that code is not linked at all.
	var (
		source  sessionSource
		cleanup = func() {}
	)
	if fake {
		source = newFakeSource(reg, uid, hostname)
		log.Printf("fakeshell mode: simulated sessions only, nothing typed is executed")
	} else {
		if source, cleanup, err = startMultiplexerSource(ctx, reg, defaultMode); err != nil {
			log.Fatal(err)
		}
	}
	defer cleanup()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		cleanup()
		os.Exit(0)
	}()

	mobileURL := serverBaseURL(*serverURL) + "/?uid=" + uid
	printBanner(uid, *serverURL, mobileURL, *noQR)

	prompter := newPairPrompter(os.Stdin, os.Stdout, pairPromptTTL)
	for {
		if err := runAgent(*serverURL, uid, hostname, key, reg, source, prompter); err != nil {
			log.Printf("server disconnected (%v), retrying in 5s…", err)
		}
		time.Sleep(5 * time.Second)
	}
}

// agentHostname is the name announced to the relay: the --hostname flag,
// else review-host in fakeshell mode (never leak the real machine name to a
// reviewer), else the OS hostname.
func agentHostname(flagValue string, fake bool) string {
	if flagValue != "" {
		return flagValue
	}
	if fake {
		return "review-host"
	}
	hostname, _ := os.Hostname()
	return hostname
}

// agentConfigDir locates the identity directory: $HOME/.config/scomp, as
// always, or the OS user config directory when HOME is unusable. A relative
// result would silently put the UID and private key under the working
// directory, so that is an error instead.
func agentConfigDir() (string, error) {
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		return filepath.Join(home, ".config", "scomp"), nil
	}
	if dir, err := os.UserConfigDir(); err == nil && filepath.IsAbs(dir) {
		return filepath.Join(dir, "scomp"), nil
	}
	return "", errors.New("cannot locate the scomp config directory: set HOME to an absolute path")
}

func parseSessionMode(value string) (sessions.SessionMode, error) {
	switch value {
	case "full":
		return sessions.ModeFull, nil
	case "readonly":
		return sessions.ModeReadonly, nil
	case "approved-only":
		return sessions.ModeApproved, nil
	default:
		return "", fmt.Errorf("invalid --mode %q (expected full, readonly, or approved-only)", value)
	}
}

func printBanner(uid, serverURL, mobileURL string, noQR bool) {
	fmt.Println()
	fmt.Println("  Scomp Agent")
	fmt.Printf("  UID:    %s\n", uid)
	fmt.Printf("  Server: %s\n", serverURL)
	fmt.Printf("  URL:    %s\n", mobileURL)
	fmt.Println()

	if !noQR {
		qr, err := qrcode.New(mobileURL, qrcode.Medium)
		if err == nil {
			fmt.Println(qr.ToSmallString(false))
		}
	}

	fmt.Println("  Scan the QR code with your phone or open the URL.")
	fmt.Println()
}

func wsToHTTP(wsURL string) string {
	wsURL = strings.TrimRight(wsURL, "/")
	if strings.HasPrefix(wsURL, "wss://") {
		return "https://" + wsURL[6:]
	}
	if strings.HasPrefix(wsURL, "ws://") {
		return "http://" + wsURL[5:]
	}
	return wsURL
}

// serverBaseURL returns the HTTP root of the relay server (scheme+host only,
// no path) so the mobile QR URL points to the browser UI, not the /agent endpoint.
func serverBaseURL(wsURL string) string {
	u, err := url.Parse(wsURL)
	if err != nil {
		return wsToHTTP(wsURL)
	}
	switch u.Scheme {
	case "wss":
		u.Scheme = "https"
	default:
		u.Scheme = "http"
	}
	u.Path = ""
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/")
}

// answerChallenge reads the server's "challenge" message, signs its nonce with
// the agent's private key, and replies with an "auth" message. The read is
// deadline-bounded so a silent relay cannot wedge the connect.
func answerChallenge(conn *websocket.Conn, key ed25519.PrivateKey) error {
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	defer conn.SetReadDeadline(time.Time{})
	_, raw, err := conn.ReadMessage()
	if err != nil {
		return err
	}
	var msg protocol.ServerMsg
	if err := json.Unmarshal(raw, &msg); err != nil {
		return err
	}
	if msg.Type != "challenge" || msg.Nonce == "" {
		return fmt.Errorf("expected challenge, got %q", msg.Type)
	}
	nonce, err := hex.DecodeString(msg.Nonce)
	if err != nil {
		return fmt.Errorf("bad challenge nonce: %w", err)
	}
	resp, _ := json.Marshal(protocol.AgentMsg{
		Type: "auth",
		Sig:  hex.EncodeToString(ed25519.Sign(key, nonce)),
	})
	return conn.WriteMessage(websocket.TextMessage, resp)
}

func runAgent(
	serverURL, uid, hostname string,
	key ed25519.PrivateKey,
	reg *sessions.Registry,
	source sessionSource,
	prompter *pairPrompter,
) error {
	conn, _, err := websocket.DefaultDialer.Dial(serverURL, nil)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Cap inbound frame size: the relay is the sole (trusted-but-remote) peer,
	// and an unbounded ReadMessage would let a compromised relay OOM the agent.
	conn.SetReadLimit(1 << 20) // 1 MiB

	hello, _ := json.Marshal(newAgentHello(uid, hostname, auth.PublicKeyHex(key)))
	if err := conn.WriteMessage(websocket.TextMessage, hello); err != nil {
		return err
	}

	// Proof-of-possession: the server replies with a challenge nonce we must sign
	// with our private key (F3). This runs before the main loop so a rogue agent
	// that only knows the uid cannot get past the handshake.
	if err := answerChallenge(conn, key); err != nil {
		return err
	}
	reader := newDeadlineReader(conn, agentReadTimeout)
	// Reconcile against the actual tmux/Screen sockets after every relay
	// reconnect. A long-running filesystem watcher can miss an event (for
	// example after an overflow); without this refresh, a relay restart would
	// receive that stale catalog until another socket event such as screen -rd.
	source.refresh()
	lazy, sessionChanges, unsubscribe := source.snapshotAndSubscribe()
	defer unsubscribe()

	sendCh := make(chan []byte, 512)
	connDone := make(chan struct{})
	connErr := make(chan error, 1)
	var closeConnOnce sync.Once
	closeConnection := func(err error) {
		closeConnOnce.Do(func() {
			if err != nil {
				connErr <- err
			}
			close(connDone)
			// Unblock ReadMessage immediately when the writer discovers a dead
			// connection. Without this, reconnect waits for the read side or the
			// network stack to notice the failure independently.
			conn.Close()
		})
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ping := time.NewTicker(agentPingInterval)
		defer ping.Stop()
		// Exit on connDone rather than on a close(sendCh): other goroutines
		// (forwarders, the main loop) may still call send() during teardown,
		// and closing sendCh under them would panic with "send on closed channel".
		for {
			select {
			case <-connDone:
				return
			case data := <-sendCh:
				conn.SetWriteDeadline(time.Now().Add(agentWriteTimeout))
				if err := conn.WriteMessage(websocket.TextMessage, data); err != nil {
					closeConnection(fmt.Errorf("write: %w", err))
					return
				}
			case <-ping.C:
				// Keep the otherwise-idle agent connection alive through reverse
				// proxies and load balancers. Gorilla handles the peer's pong in
				// ReadMessage; all writes stay in this one goroutine.
				conn.SetWriteDeadline(time.Now().Add(agentWriteTimeout))
				if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
					closeConnection(fmt.Errorf("ping: %w", err))
					return
				}
			}
		}
	}()

	send := func(msg protocol.AgentMsg) {
		data, _ := json.Marshal(msg)
		select {
		case sendCh <- data:
		case <-connDone:
		default:
			// Dropping terminal input/control/output silently corrupts the remote
			// view. Reconnect instead; the next attach receives a fresh snapshot.
			closeConnection(fmt.Errorf("outbound queue full"))
		}
	}

	// sendOK queues msg like send and reports whether it was queued on this
	// still-open connection.
	sendOK := func(msg protocol.AgentMsg) bool {
		data, _ := json.Marshal(msg)
		select {
		case <-connDone:
			return false
		default:
		}
		select {
		case sendCh <- data:
			return true
		case <-connDone:
			return false
		default:
			closeConnection(fmt.Errorf("outbound queue full"))
			return false
		}
	}
	defer prompter.connected(sendOK)()

	// sendWait blocks until msg is queued or the connection is torn down. The
	// session forwarders use it so a burst of snapshot chunks cannot overflow
	// the queue for other sessions; the writer always drains it under a write
	// deadline, so this cannot wedge.
	sendWait := func(msg protocol.AgentMsg) bool {
		data, _ := json.Marshal(msg)
		select {
		case sendCh <- data:
			return true
		case <-connDone:
			return false
		}
	}

	sendSessionAdd := func(id, cmd string, created time.Time, mode sessions.SessionMode, active bool, cols, rows uint16) {
		send(protocol.AgentMsg{
			Type:      "session_add",
			SessionID: id,
			Info: &protocol.SessionInfo{
				ID:      id,
				Cmd:     cmd,
				Created: created,
				Mode:    protocol.SessionMode(mode),
				Active:  active,
				Cols:    cols,
				Rows:    rows,
			},
		})
	}

	modes := make(map[string]sessions.SessionMode)
	sessionEnded := make(chan *forwarder, 64)

	// forwarders maps an active session to its forwarder. It is owned by this
	// function's main loop (startForwarder, requestSnapshot, and
	// finishSession only run there).
	forwarders := make(map[string]*forwarder)

	startForwarder := func(id string) {
		sess, ok := reg.Get(id)
		if !ok {
			return
		}
		outputCh := make(chan stream.Event, 256)
		sess.Subscribe(outputCh, func() {
			closeConnection(fmt.Errorf("PTY output subscriber too slow"))
		})
		fw := &forwarder{id: id, events: outputCh, exited: make(chan struct{})}
		forwarders[id] = fw

		wg.Add(1)
		go func() {
			defer wg.Done()
			ended := false
			defer func() {
				sess.Unsubscribe(outputCh)
				// exited first: finishSession may be waiting for it while
				// this goroutine waits for room in sessionEnded.
				close(fw.exited)
				if ended {
					select {
					case sessionEnded <- fw:
					case <-connDone:
					}
				}
			}()
			for {
				select {
				case <-connDone:
					return
				case <-sess.Done():
					ended = true
					return
				case ev := <-outputCh:
					// Output and snapshots for this session leave through this
					// one goroutine in stream order, so a snapshot batch is never
					// interleaved with the session's live output.
					// Both wait for queue space: backpressure then reaches the
					// bounded PTY subscriber channel, whose overflow reconnects.
					if ev.Snapshot {
						sendSnapshot(id, ev.ClientID, ev.Data, sendWait)
						continue
					}
					sendWait(protocol.AgentMsg{
						Type:      "output",
						SessionID: id,
						Data:      base64.StdEncoding.EncodeToString(ev.Data),
					})
				}
			}
		}()
	}

	// requestSnapshot answers client_attach. For an active session the ring is
	// captured inside the PTY's output path and queued on the session's
	// forwarder, so the snapshot sits at an exact point of the session's output
	// stream: it contains everything sent before it and nothing sent after.
	// A session with no PTY has emitted nothing, so its snapshot is empty.
	requestSnapshot := func(sessionID, clientID string) {
		sess, active := reg.Get(sessionID)
		fw, forwarding := forwarders[sessionID]
		if !active || !forwarding {
			sendSnapshot(sessionID, clientID, nil, func(msg protocol.AgentMsg) bool {
				send(msg)
				return true
			})
			return
		}
		if !sess.RequestSnapshot(fw.events, clientID) {
			closeConnection(fmt.Errorf("PTY output subscriber too slow"))
		}
	}

	lazyMap := make(map[string]*lazySession, len(lazy))
	availableLazy := make(map[string]lazySession, len(lazy))

	// finishSession retires an ended session's forwarder exactly once and in
	// order: wait for the forwarder to stop (its last output is queued), send
	// session_remove, and re-advertise the stable catalog entry as inactive.
	// `screen -rd` ends the agent's `screen -x` display but not the Screen
	// session, so it stays attachable from Android/web. A stale notification
	// for a forwarder that was already retired is ignored.
	finishSession := func(fw *forwarder) {
		if forwarders[fw.id] != fw {
			return
		}
		select {
		case <-fw.exited:
		case <-connDone:
			return
		}
		delete(forwarders, fw.id)
		delete(modes, fw.id)
		send(protocol.AgentMsg{Type: "session_remove", SessionID: fw.id})
		if ls, ok := restoreLazySession(fw.id, availableLazy, lazyMap); ok {
			sendSessionAdd(ls.id, ls.cmd, ls.created, ls.mode, false, 0, 0)
		}
	}
	// finishIfEnded handles a client_attach that arrives after a session's PTY
	// ended but before the main loop saw the forwarder's notification: the
	// session is retired first, so the attach reactivates the restored lazy
	// entry instead of being answered from a dead PTY.
	finishIfEnded := func(id string) {
		fw, forwarding := forwarders[id]
		if !forwarding {
			return
		}
		if _, alive := reg.Get(id); alive {
			return
		}
		finishSession(fw)
	}
	for i := range lazy {
		ls := &lazy[i]
		availableLazy[ls.id] = *ls
		if _, active := reg.Get(ls.id); active {
			modes[ls.id] = ls.mode
			startForwarder(ls.id)
			sendSessionAdd(ls.id, ls.cmd, ls.created, ls.mode, true, 0, 0)
		} else {
			sendSessionAdd(ls.id, ls.cmd, ls.created, ls.mode, false, 0, 0)
			lazyMap[ls.id] = ls
		}
	}

	env := &serverMsgEnv{
		reg:             reg,
		modes:           modes,
		lazyMap:         lazyMap,
		send:            send,
		sendSessionAdd:  sendSessionAdd,
		startForwarder:  startForwarder,
		requestSnapshot: requestSnapshot,
		finishIfEnded:   finishIfEnded,
		pairRequest:     prompter.request,
	}

	// Read incoming server messages in a goroutine so we can also select on
	// event-driven multiplexer lifecycle changes.
	readCh := make(chan protocol.ServerMsg, 64)
	wg.Add(1)
	go func() {
		defer wg.Done()
		readServerMessages(reader, readCh, connDone, closeConnection)
	}()

	for {
		select {
		case err := <-connErr:
			wg.Wait()
			return err

		case msg, ok := <-readCh:
			if !ok {
				wg.Wait()
				select {
				case err := <-connErr:
					return err
				default:
					return fmt.Errorf("connection closed")
				}
			}
			handleServerMsg(msg, env)

		case change := <-sessionChanges:
			if change.removeID != "" {
				delete(lazyMap, change.removeID)
				delete(availableLazy, change.removeID)
				delete(modes, change.removeID)
				send(protocol.AgentMsg{Type: "session_remove", SessionID: change.removeID})
				continue
			}
			if change.add == nil {
				continue
			}
			ls := *change.add
			availableLazy[ls.id] = ls
			lazyMap[ls.id] = &ls
			sendSessionAdd(ls.id, ls.cmd, ls.created, ls.mode, false, 0, 0)

		case fw := <-sessionEnded:
			finishSession(fw)
		}
	}
}

// forwarder is one active session's output pump to the relay.
type forwarder struct {
	id     string
	events chan stream.Event
	exited chan struct{} // closed once the goroutine stops sending
}

type messageReader interface {
	ReadMessage() (messageType int, p []byte, err error)
}

// deadlineReader keeps a rolling read deadline on conn: it is extended by
// every received data message, ping, and pong. Pings are still answered with
// pongs by wrapping the connection's default ping handler. All extensions
// happen inside ReadMessage, i.e. on the single reader goroutine.
type deadlineReader struct {
	conn    *websocket.Conn
	timeout time.Duration
}

func newDeadlineReader(conn *websocket.Conn, timeout time.Duration) *deadlineReader {
	r := &deadlineReader{conn: conn, timeout: timeout}
	replyPong := conn.PingHandler()
	conn.SetPingHandler(func(appData string) error {
		r.extend()
		return replyPong(appData)
	})
	conn.SetPongHandler(func(string) error {
		r.extend()
		return nil
	})
	r.extend()
	return r
}

func (r *deadlineReader) extend() {
	r.conn.SetReadDeadline(time.Now().Add(r.timeout))
}

func (r *deadlineReader) ReadMessage() (int, []byte, error) {
	messageType, p, err := r.conn.ReadMessage()
	if err == nil {
		r.extend()
	}
	return messageType, p, err
}

// readServerMessages decodes relay messages into readCh until the connection
// fails or connDone closes, then closes readCh. Delivery selects on connDone:
// once teardown starts the main loop stops draining readCh, and a blocking
// send into a full channel would deadlock its wg.Wait().
func readServerMessages(
	conn messageReader,
	readCh chan<- protocol.ServerMsg,
	connDone <-chan struct{},
	closeConnection func(error),
) {
	defer close(readCh)
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			closeConnection(fmt.Errorf("read: %w", err))
			return
		}
		var msg protocol.ServerMsg
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		select {
		case readCh <- msg:
		case <-connDone:
			return
		}
	}
}

func newAgentHello(uid, hostname, publicKey string) protocol.AgentMsg {
	return protocol.AgentMsg{
		Type:     "hello",
		UID:      uid,
		Version:  version,
		Hostname: hostname,
		PubKey:   publicKey,
	}
}

func restoreLazySession(
	id string,
	available map[string]lazySession,
	lazyMap map[string]*lazySession,
) (lazySession, bool) {
	ls, ok := available[id]
	if !ok {
		return lazySession{}, false
	}
	entry := ls
	lazyMap[id] = &entry
	return ls, true
}

// serverMsgEnv is the per-connection state and callbacks handleServerMsg
// acts on. It is owned by runAgent's main loop.
type serverMsgEnv struct {
	reg             *sessions.Registry
	modes           map[string]sessions.SessionMode
	lazyMap         map[string]*lazySession
	send            func(protocol.AgentMsg)
	sendSessionAdd  func(id, cmd string, created time.Time, mode sessions.SessionMode, active bool, cols, rows uint16)
	startForwarder  func(id string)
	requestSnapshot func(sessionID, clientID string)
	finishIfEnded   func(id string) // optional; see runAgent
	pairRequest     func(pairID string)
}

func handleServerMsg(msg protocol.ServerMsg, env *serverMsgEnv) {
	reg, modes, lazyMap := env.reg, env.modes, env.lazyMap
	switch msg.Type {
	case "input":
		sess, ok := reg.Get(msg.SessionID)
		if !ok {
			return
		}
		data, err := base64.StdEncoding.DecodeString(msg.Data)
		if err != nil {
			return
		}
		// A session missing from modes (e.g. mid-rename or exit) yields the
		// empty mode, which inputAllowed rejects.
		if !inputAllowed(modes[msg.SessionID], data) {
			return
		}
		sess.Write(data)

	case "resize":
		sess, ok := reg.Get(msg.SessionID)
		if !ok {
			return
		}
		// Resizing changes the shared tmux/Screen PTY seen by the local user,
		// so read-only viewers (and sessions with no known mode) may not do it.
		if !resizeAllowed(modes[msg.SessionID]) {
			return
		}
		if err := sess.Resize(msg.Cols, msg.Rows); err != nil {
			log.Printf("resize %s to %dx%d: %v", msg.SessionID, msg.Cols, msg.Rows, err)
		}

	case "client_attach":
		if env.finishIfEnded != nil {
			env.finishIfEnded(msg.SessionID)
		}
		// cols/rows only size a lazy session's new PTY. Attaching never resizes
		// an existing PTY, and 0 (sent for read-only clients) means "no size
		// preference": use the default only when the PTY must be created.
		if ls, ok := lazyMap[msg.SessionID]; ok {
			if _, already := reg.Get(ls.id); !already {
				cols, rows := msg.Cols, msg.Rows
				if cols == 0 {
					cols = 80
				}
				if rows == 0 {
					rows = 24
				}
				if err := ls.activate(cols, rows); err != nil {
					log.Printf("activate %s (%s): %v", ls.cmd, ls.id, err)
					rejectAttach(env, ls, msg.ClientID)
					return
				}
				modes[ls.id] = ls.mode
				env.startForwarder(ls.id)
				// Notify the server (and browser) that the session is now live.
				env.sendSessionAdd(ls.id, ls.cmd, ls.created, ls.mode, true, cols, rows)
				log.Printf("activated: %s (%s)", ls.cmd, ls.id)
			}
			delete(lazyMap, ls.id)
		}
		env.requestSnapshot(msg.SessionID, msg.ClientID)

	case "pair_request":
		// A signed-in browser asked to link this host. Prompt on the terminal;
		// the user must type the PIN shown in their browser. This proves TTY
		// access to the host, not just knowledge of the uid (F1). The prompt
		// runs on its own goroutine, so stdin never stalls the read loop.
		if env.pairRequest != nil {
			env.pairRequest(msg.PairID)
		}
	}
}

// rejectAttach answers an attach whose lazy session failed to activate, so
// the client is closed at once ("session ended") instead of waiting for the
// relay's snapshot timeout: an empty snapshot completes the client's replay,
// session_remove makes the relay close the session's clients, and the entry
// is re-advertised inactive so it stays listed and can be attached again.
func rejectAttach(env *serverMsgEnv, ls *lazySession, clientID string) {
	sendSnapshot(ls.id, clientID, nil, func(msg protocol.AgentMsg) bool {
		env.send(msg)
		return true
	})
	env.send(protocol.AgentMsg{Type: "session_remove", SessionID: ls.id})
	if env.sendSessionAdd != nil {
		env.sendSessionAdd(ls.id, ls.cmd, ls.created, ls.mode, false, 0, 0)
	}
}

// sendSnapshot emits one attach replay as snapshot_start, ordered
// snapshot_chunk messages of at most protocol.SnapshotChunkBytes raw bytes
// (seq 1..n), and snapshot_end carrying the final seq. It stops early if enqueue
// fails; the relay then times the client out instead of replaying a partial
// history.
func sendSnapshot(sessionID, clientID string, data []byte, enqueue func(protocol.AgentMsg) bool) {
	if !enqueue(protocol.AgentMsg{Type: "snapshot_start", SessionID: sessionID, ClientID: clientID, Total: len(data)}) {
		return
	}
	var seq uint32
	for offset := 0; offset < len(data); offset += protocol.SnapshotChunkBytes {
		seq++
		chunk := data[offset:min(offset+protocol.SnapshotChunkBytes, len(data))]
		if !enqueue(protocol.AgentMsg{
			Type:      "snapshot_chunk",
			SessionID: sessionID,
			ClientID:  clientID,
			Seq:       seq,
			Data:      base64.StdEncoding.EncodeToString(chunk),
		}) {
			return
		}
	}
	enqueue(protocol.AgentMsg{Type: "snapshot_end", SessionID: sessionID, ClientID: clientID, Seq: seq})
}

// inputAllowed reports whether remote input may be written to a session in the
// given mode. It fails closed: only full mode passes arbitrary input, and
// approved-only passes the approved sequences; readonly, empty (session not in
// the mode table), and unknown modes drop everything.
func inputAllowed(mode sessions.SessionMode, data []byte) bool {
	switch mode {
	case sessions.ModeFull:
		return true
	case sessions.ModeApproved:
		return isApproved(data)
	default:
		return false
	}
}

// resizeAllowed reports whether a remote client may resize a session's PTY.
// Like inputAllowed it fails closed for readonly, missing, and unknown modes.
func resizeAllowed(mode sessions.SessionMode) bool {
	return mode == sessions.ModeFull || mode == sessions.ModeApproved
}

var approvedSequences = [][]byte{
	[]byte("y\r"), []byte("y\n"),
	[]byte("n\r"), []byte("n\n"),
	{0x03}, // Ctrl+C
	{0x0d}, // Enter
	{0x09}, // Tab
	{0x1b}, // Esc
}

func isApproved(data []byte) bool {
	for _, seq := range approvedSequences {
		if len(data) == len(seq) {
			match := true
			for i := range seq {
				if data[i] != seq[i] {
					match = false
					break
				}
			}
			if match {
				return true
			}
		}
	}
	return false
}
