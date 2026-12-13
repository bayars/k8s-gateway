package ssh

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/crypto/ssh"

	"github.com/safabayar/gateway/internal/config"
	"github.com/safabayar/gateway/internal/logger"
)


// BastionServer implements SSH bastion/jump server functionality
type BastionServer struct {
	config             *config.ConfigHolder
	sshConfig          *ssh.ServerConfig
	authorizedKeys     map[string]ssh.PublicKey
	authorizedKeysPath string
	listener           net.Listener
	watcher            *fsnotify.Watcher
	mu                 sync.RWMutex
}

// NewBastionServer creates a new SSH bastion server
func NewBastionServer(cfg *config.ConfigHolder, hostKeyPath string, authorizedKeysPath string) (*BastionServer, error) {
	bs := &BastionServer{
		config:             cfg,
		authorizedKeys:     make(map[string]ssh.PublicKey),
		authorizedKeysPath: authorizedKeysPath,
	}

	// Load authorized keys for client authentication
	if err := bs.loadAuthorizedKeys(authorizedKeysPath); err != nil {
		return nil, fmt.Errorf("failed to load authorized keys: %w", err)
	}

	// Refuse to start if no authorized keys are configured — accepting all keys
	// would allow any SSH client to authenticate, which is a critical bypass.
	bs.mu.RLock()
	keyCount := len(bs.authorizedKeys)
	bs.mu.RUnlock()
	if keyCount == 0 {
		return nil, fmt.Errorf("no authorized keys loaded from %q: configure at least one public key before starting the SSH bastion", authorizedKeysPath)
	}

	// Start watching for authorized keys changes
	if err := bs.watchAuthorizedKeys(); err != nil {
		logger.Log.WithError(err).Warn("Failed to start authorized keys watcher, dynamic updates disabled")
	}

	// Configure SSH server
	sshConfig := &ssh.ServerConfig{
		PublicKeyCallback: bs.publicKeyCallback,
		// Accept password auth so agents can use sshpass without needing a key.
		// The provided password is stored and forwarded to the target device.
		PasswordCallback: func(conn ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			logger.Log.Infof("Password authentication accepted for user %s", conn.User())
			return &ssh.Permissions{
				Extensions: map[string]string{
					"auth-method":     "password",
					"device-password": string(password),
				},
			}, nil
		},
	}

	// Load host key
	hostKey, err := loadHostKey(hostKeyPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load host key: %w", err)
	}
	sshConfig.AddHostKey(hostKey)

	bs.sshConfig = sshConfig
	return bs, nil
}

// loadAuthorizedKeys loads public keys for client authentication
func (bs *BastionServer) loadAuthorizedKeys(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		// If file doesn't exist, create empty map
		if os.IsNotExist(err) {
			logger.Log.Warn("Authorized keys file not found, will accept all keys (INSECURE)")
			return nil
		}
		return err
	}

	newKeys := make(map[string]ssh.PublicKey)
	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		pubKey, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil {
			logger.Log.WithError(err).Warnf("Failed to parse authorized key: %s", line)
			continue
		}

		newKeys[string(pubKey.Marshal())] = pubKey
		if comment != "" {
			logger.Log.Debugf("Loaded key for: %s", comment)
		}
	}

	// Thread-safe update of authorized keys
	bs.mu.Lock()
	bs.authorizedKeys = newKeys
	bs.mu.Unlock()

	logger.Log.Infof("Loaded %d authorized keys", len(newKeys))
	return nil
}

// watchAuthorizedKeys starts watching the authorized keys file for changes
func (bs *BastionServer) watchAuthorizedKeys() error {
	if bs.authorizedKeysPath == "" {
		return nil
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("failed to create watcher: %w", err)
	}
	bs.watcher = watcher

	// Watch the directory containing the file (needed for ConfigMap updates in K8s)
	dir := filepath.Dir(bs.authorizedKeysPath)

	go func() {
		for {
			select {
			case event, ok := <-watcher.Events:
				if !ok {
					return
				}
				// Check if our file was modified (or the symlink was updated)
				if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Remove) != 0 {
					// Check if this event is for our file or the directory
					if event.Name == bs.authorizedKeysPath ||
						filepath.Base(event.Name) == filepath.Base(bs.authorizedKeysPath) ||
						event.Name == dir ||
						strings.Contains(event.Name, "..data") { // K8s ConfigMap symlink update
						logger.Log.Info("Authorized keys file changed, reloading...")
						if err := bs.loadAuthorizedKeys(bs.authorizedKeysPath); err != nil {
							logger.Log.WithError(err).Error("Failed to reload authorized keys")
						}
					}
				}
			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				logger.Log.WithError(err).Error("Watcher error")
			}
		}
	}()

	// Add the directory to the watcher
	if err := watcher.Add(dir); err != nil {
		return fmt.Errorf("failed to watch directory %s: %w", dir, err)
	}

	logger.Log.Infof("Watching for authorized keys changes in: %s", dir)
	return nil
}

// loadHostKey loads or generates SSH host key
func loadHostKey(path string) (ssh.Signer, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		logger.Log.Infof("Host key not found, generating new key at %s", path)
		return generateHostKey(path)
	}

	privateBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	return ssh.ParsePrivateKey(privateBytes)
}

// generateHostKey generates a new SSH host key
func generateHostKey(path string) (ssh.Signer, error) {
	// For simplicity, we'll create a key using ssh-keygen
	// In production, use crypto/ed25519 or crypto/rsa to generate keys programmatically
	logger.Log.Error("Host key generation not implemented. Please generate using: ssh-keygen -t ed25519 -f " + path)
	return nil, fmt.Errorf("host key file not found: %s", path)
}

// publicKeyCallback validates client public keys
func (bs *BastionServer) publicKeyCallback(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	logger.Log.WithFields(map[string]interface{}{
		"user":     conn.User(),
		"remote":   conn.RemoteAddr().String(),
		"key_type": key.Type(),
	}).Debug("Public key authentication attempt")

	// Thread-safe read of authorized keys
	bs.mu.RLock()
	_, exists := bs.authorizedKeys[string(key.Marshal())]
	bs.mu.RUnlock()

	// Check if key is authorized
	if exists {
		logger.Log.Infof("Accepted public key for user %s", conn.User())
		return &ssh.Permissions{
			Extensions: map[string]string{
				"pubkey-fp": ssh.FingerprintSHA256(key),
			},
		}, nil
	}

	logger.Log.Warnf("Rejected public key for user %s (fingerprint: %s)", conn.User(), ssh.FingerprintSHA256(key))
	return nil, fmt.Errorf("unknown public key for %s", conn.User())
}

// Start starts the SSH bastion server
func (bs *BastionServer) Start(address string) error {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", address, err)
	}

	bs.listener = listener
	logger.Log.Infof("SSH bastion server listening on %s", address)

	for {
		conn, err := listener.Accept()
		if err != nil {
			logger.Log.WithError(err).Error("Failed to accept connection")
			continue
		}

		go bs.handleConnection(conn)
	}
}

// handleConnection handles an incoming SSH connection
func (bs *BastionServer) handleConnection(netConn net.Conn) {
	logger.Log.Infof("New connection from %s", netConn.RemoteAddr())

	// Perform SSH handshake
	sshConn, chans, reqs, err := ssh.NewServerConn(netConn, bs.sshConfig)
	if err != nil {
		logger.Log.WithError(err).Error("Failed to handshake")
		_ = netConn.Close()
		return
	}
	defer func() { _ = sshConn.Close() }()

	logger.Log.Infof("SSH connection established for user %s from %s", sshConn.User(), sshConn.RemoteAddr())

	// Discard global requests
	go ssh.DiscardRequests(reqs)

	// Handle channels
	for newChannel := range chans {
		go bs.handleChannel(sshConn, newChannel)
	}
}

// handleChannel handles an SSH channel (session, direct-tcpip, etc.)
func (bs *BastionServer) handleChannel(sshConn *ssh.ServerConn, newChannel ssh.NewChannel) {
	logger.Log.Debugf("New channel type: %s", newChannel.ChannelType())

	switch newChannel.ChannelType() {
	case "session":
		bs.handleSession(sshConn, newChannel)
	case "direct-tcpip":
		bs.handleDirectTCPIP(sshConn, newChannel)
	default:
		_ = newChannel.Reject(ssh.UnknownChannelType, fmt.Sprintf("unknown channel type: %s", newChannel.ChannelType()))
	}
}

// ptyRequestMsg represents a PTY request payload
type ptyRequestMsg struct {
	Term     string
	Columns  uint32
	Rows     uint32
	Width    uint32
	Height   uint32
	Modelist []byte
}

// windowChangeMsg represents a window-change request payload
type windowChangeMsg struct {
	Columns uint32
	Rows    uint32
	Width   uint32
	Height  uint32
}

// handleSession handles an SSH session channel
func (bs *BastionServer) handleSession(sshConn *ssh.ServerConn, newChannel ssh.NewChannel) {
	channel, requests, err := newChannel.Accept()
	if err != nil {
		logger.Log.WithError(err).Error("Failed to accept channel")
		return
	}
	defer func() { _ = channel.Close() }()

	username := sshConn.User()

	// If the SSH username matches a device name in the inventory, treat this as a
	// direct device connection (no ProxyJump needed). The user SSHes as:
	//   ssh srl1@gateway.safabayar.net   (username = device key)
	// and the bastion auto-proxies to that device instead of showing the shell.
	cfg := bs.config.Get()
	var autoProxyDevice *config.DeviceConfig
	if dev, exists := cfg.Devices[username]; exists {
		devCopy := dev
		autoProxyDevice = &devCopy
		logger.Log.Infof("Username %q matches device in inventory — will auto-proxy on shell request", username)
	}

	// Terminal info from client
	var termInfo ptyRequestMsg
	termInfo.Term = "xterm-256color"
	termInfo.Columns = 80
	termInfo.Rows = 24

	// Handle session requests (shell, exec, pty-req, etc.)
	for req := range requests {
		switch req.Type {
		case "pty-req":
			// Parse PTY request to get terminal size
			if err := ssh.Unmarshal(req.Payload, &termInfo); err != nil {
				logger.Log.WithError(err).Warn("Failed to parse pty-req")
			}
			logger.Log.Infof("PTY request: term=%s, cols=%d, rows=%d", termInfo.Term, termInfo.Columns, termInfo.Rows)
			// Use defaults if client didn't send terminal size
			if termInfo.Columns == 0 {
				termInfo.Columns = 120
			}
			if termInfo.Rows == 0 {
				termInfo.Rows = 30
			}
			logger.Log.Infof("PTY size (after defaults): cols=%d, rows=%d", termInfo.Columns, termInfo.Rows)
			_ = req.Reply(true, nil)

		case "shell":
			_ = req.Reply(true, nil)
			if autoProxyDevice != nil {
				// Direct device session: username is a device key → auto-proxy
				bs.autoProxyDeviceSession(channel, username, autoProxyDevice, &termInfo, requests)
			} else {
				// Normal bastion interactive shell
				bs.runInteractiveShellWithPty(channel, username, &termInfo, requests)
			}
			return

		case "exec":
			// Parse command from SSH exec payload (4-byte length prefix)
			command := string(req.Payload[4:])

			logger.Log.Infof("Exec request from %s: %s", username, command)

			// Non-interactive agent path: SSH username is the device key.
			// Agents use: sshpass -p DEVICEPASS ssh DEVICENAME@GATEWAY "command"
			if autoProxyDevice != nil {
				_ = req.Reply(true, nil)
				bs.executeNonInteractive(channel, sshConn, autoProxyDevice, username, command)
				return
			}

			// Interactive format: "ssh <device-fqdn>"
			bs.handleCommandWithPty(channel, username, command, &termInfo, requests)
			_ = req.Reply(true, nil)
			return

		default:
			_ = req.Reply(false, nil)
		}
	}
}

// autoProxyDeviceSession handles a direct device session when the SSH username matches
// a device name. Prompts for device credentials then transparently proxies.
func (bs *BastionServer) autoProxyDeviceSession(channel ssh.Channel, defaultUsername string, device *config.DeviceConfig, termInfo *ptyRequestMsg, requests <-chan *ssh.Request) {
	_, _ = fmt.Fprintf(channel, "Connecting to %s (%s)...\r\n", defaultUsername, device.Hostname)

	// Prompt for device username (default = SSH username = device key)
	_, _ = fmt.Fprintf(channel, "Username [%s]: ", defaultUsername)
	usernameInput, err := bs.readLine(channel)
	if err != nil {
		_, _ = fmt.Fprintf(channel, "Error reading username: %s\r\n", err)
		return
	}
	deviceUsername := strings.TrimSpace(usernameInput)
	if deviceUsername == "" {
		deviceUsername = defaultUsername
	}

	// Prompt for device password
	_, _ = channel.Write([]byte("Password: "))
	password, err := bs.readPassword(channel)
	if err != nil {
		_, _ = fmt.Fprintf(channel, "\r\nError reading password: %s\r\n", err)
		return
	}
	_, _ = channel.Write([]byte("\r\n"))

	logger.Log.Infof("Auto-proxying to device %s as user %s", device.Hostname, deviceUsername)
	bs.proxyToDeviceWithPty(channel, device, deviceUsername, password, termInfo, requests)
}

// runInteractiveShellWithPty provides an interactive shell with PTY support
func (bs *BastionServer) runInteractiveShellWithPty(channel ssh.Channel, username string, termInfo *ptyRequestMsg, requests <-chan *ssh.Request) {
	// Pass termInfo and requests to runInteractiveShell so PTY info is available
	// when user types 'ssh <device>'
	bs.runInteractiveShellWithTermInfo(channel, username, termInfo, requests)
}

// runInteractiveShellWithTermInfo provides an interactive shell with optional PTY info
func (bs *BastionServer) runInteractiveShellWithTermInfo(channel ssh.Channel, username string, termInfo *ptyRequestMsg, requests <-chan *ssh.Request) {
	// Send welcome banner
	_, _ = channel.Write([]byte("\r\n"))
	_, _ = channel.Write([]byte("╔══════════════════════════════════════════════════════════════╗\r\n"))
	_, _ = channel.Write([]byte("║           Welcome to the Gateway Bastion Server              ║\r\n"))
	_, _ = channel.Write([]byte("╚══════════════════════════════════════════════════════════════╝\r\n"))
	_, _ = channel.Write([]byte("\r\n"))
	_, _ = channel.Write([]byte("Available devices:\r\n"))

	cfg := bs.config.Get()
	for deviceName := range cfg.Devices {
		_, _ = fmt.Fprintf(channel, "  • %s.%s\r\n", deviceName, cfg.Settings.DomainSuffix)
	}

	_, _ = channel.Write([]byte("\r\n"))
	_, _ = channel.Write([]byte("Commands:\r\n"))
	_, _ = channel.Write([]byte("  ssh <device-fqdn>  - Connect to a device\r\n"))
	_, _ = channel.Write([]byte("  list               - Show available devices\r\n"))
	_, _ = channel.Write([]byte("  exit               - Close connection\r\n"))
	_, _ = channel.Write([]byte("\r\n"))

	// Interactive command loop
	for {
		_, _ = channel.Write([]byte("bastion> "))

		// Read command line with simple line editing
		line, err := bs.readLine(channel)
		if err != nil {
			logger.Log.WithError(err).Debug("Error reading from channel")
			return
		}

		command := strings.TrimSpace(line)
		if command == "" {
			continue
		}

		logger.Log.Infof("Interactive command from %s: %s", username, command)

		switch {
		case command == "exit" || command == "quit":
			_, _ = channel.Write([]byte("Goodbye!\r\n"))
			return

		case command == "list" || command == "ls":
			_, _ = channel.Write([]byte("\r\nAvailable devices:\r\n"))
			lsCfg := bs.config.Get()
			for deviceName := range lsCfg.Devices {
				_, _ = fmt.Fprintf(channel, "  • %s.%s\r\n", deviceName, lsCfg.Settings.DomainSuffix)
			}
			_, _ = channel.Write([]byte("\r\n"))

		case strings.HasPrefix(command, "ssh "):
			// Use PTY-aware handler if we have termInfo
			if termInfo != nil {
				bs.handleCommandWithPty(channel, username, command, termInfo, requests)
			} else {
				bs.handleCommand(channel, username, command)
			}
			// After device session ends, show prompt again
			_, _ = channel.Write([]byte("\r\n"))

		default:
			_, _ = fmt.Fprintf(channel, "Unknown command: %s\r\n", command)
			_, _ = channel.Write([]byte("Use 'ssh <device-fqdn>' to connect or 'exit' to quit\r\n"))
		}
	}
}

// readLine reads a line from the channel with basic line editing
func (bs *BastionServer) readLine(channel ssh.Channel) (string, error) {
	var line []byte
	buf := make([]byte, 1)

	for {
		n, err := channel.Read(buf)
		if err != nil {
			return "", err
		}
		if n == 0 {
			continue
		}

		char := buf[0]

		switch char {
		case '\r', '\n':
			_, _ = channel.Write([]byte("\r\n"))
			return string(line), nil

		case 127, 8: // Backspace or Delete
			if len(line) > 0 {
				line = line[:len(line)-1]
				_, _ = channel.Write([]byte("\b \b")) // Erase character on screen
			}

		case 3: // Ctrl+C
			_, _ = channel.Write([]byte("^C\r\n"))
			return "", fmt.Errorf("interrupted")

		case 4: // Ctrl+D
			if len(line) == 0 {
				return "exit", nil
			}

		default:
			if char >= 32 && char < 127 {
				line = append(line, char)
				_, _ = channel.Write([]byte{char}) // Echo character
			}
		}
	}
}

// handleCommandWithPty processes ssh commands with PTY info
func (bs *BastionServer) handleCommandWithPty(channel ssh.Channel, defaultUsername, command string, termInfo *ptyRequestMsg, requests <-chan *ssh.Request) {
	parts := strings.Fields(command)
	if len(parts) < 2 || parts[0] != "ssh" {
		_, _ = channel.Write([]byte("Error: Invalid command format. Use: ssh <device-fqdn>\r\n"))
		return
	}

	targetFQDN := parts[1]

	// Get device config
	device, deviceName, err := bs.config.Get().GetDeviceByFQDN(targetFQDN)
	if err != nil {
		_, _ = fmt.Fprintf(channel, "Error: %s\r\n", err)
		return
	}

	_, _ = fmt.Fprintf(channel, "Connecting to %s (%s)...\r\n", deviceName, device.Hostname)

	// Prompt for username
	_, _ = fmt.Fprintf(channel, "Username [%s]: ", defaultUsername)
	usernameInput, err := bs.readLine(channel)
	if err != nil {
		_, _ = fmt.Fprintf(channel, "Error reading username: %s\r\n", err)
		return
	}

	// Use default if empty
	username := strings.TrimSpace(usernameInput)
	if username == "" {
		username = defaultUsername
	}

	// Prompt for password
	_, _ = channel.Write([]byte("Password: "))
	password, err := bs.readPassword(channel)
	if err != nil {
		_, _ = fmt.Fprintf(channel, "\r\nError reading password: %s\r\n", err)
		return
	}
	_, _ = channel.Write([]byte("\r\n"))

	// Connect to target device with PTY info
	logger.Log.Infof("Proxying to device with PTY: cols=%d, rows=%d, term=%s", termInfo.Columns, termInfo.Rows, termInfo.Term)
	bs.proxyToDeviceWithPty(channel, device, username, password, termInfo, requests)
}

// executeNonInteractive runs a command on a device non-interactively.
// device is already resolved from the SSH username (the device key).
// The device username comes from device.Username in config; the password from PasswordCallback.
// Agents use: sshpass -p DEVICEPASS ssh DEVICENAME@GATEWAY "command"
func (bs *BastionServer) executeNonInteractive(channel ssh.Channel, sshConn *ssh.ServerConn, device *config.DeviceConfig, deviceName, command string) {
	password := ""
	if sshConn.Permissions != nil {
		password = sshConn.Permissions.Extensions["device-password"]
	}
	if password == "" {
		_, _ = fmt.Fprintf(channel, "error: no password available — use sshpass -p PASS\n")
		return
	}

	deviceUser := device.Username
	if deviceUser == "" {
		_, _ = fmt.Fprintf(channel, "error: no username configured for device %s\n", deviceName)
		return
	}

	logger.Log.Infof("Non-interactive exec on %s (%s) as %s: %s", deviceName, device.Hostname, deviceUser, command)

	kbdAuth := ssh.RetryableAuthMethod(ssh.KeyboardInteractive(
		func(_, _ string, questions []string, _ []bool) ([]string, error) {
			answers := make([]string, len(questions))
			for i := range questions {
				answers[i] = password
			}
			return answers, nil
		}), 3)
	targetConfig := &ssh.ClientConfig{
		User: deviceUser,
		Auth: []ssh.AuthMethod{
			ssh.Password(password),
			kbdAuth,
		},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	}

	targetAddr := fmt.Sprintf("%s:%d", device.Hostname, device.SSHPort)
	targetConn, err := ssh.Dial("tcp", targetAddr, targetConfig)
	if err != nil {
		_, _ = fmt.Fprintf(channel, "error: failed to connect to %s: %s\n", deviceName, err)
		return
	}
	defer func() { _ = targetConn.Close() }()

	session, err := targetConn.NewSession()
	if err != nil {
		_, _ = fmt.Fprintf(channel, "error: failed to create session: %s\n", err)
		return
	}
	defer func() { _ = session.Close() }()

	session.Stdout = channel
	session.Stderr = channel

	exitCode := 0
	if err := session.Run(command); err != nil {
		logger.Log.WithError(err).Warnf("Command on %s exited with error", deviceName)
		exitCode = 1
		if exitErr, ok := err.(*ssh.ExitError); ok {
			exitCode = exitErr.ExitStatus()
		}
	}

	exitStatusPayload := ssh.Marshal(struct{ Status uint32 }{uint32(exitCode)})
	_, _ = channel.SendRequest("exit-status", false, exitStatusPayload)
}

// handleCommand processes ssh commands (legacy without PTY)
func (bs *BastionServer) handleCommand(channel ssh.Channel, defaultUsername, command string) {
	parts := strings.Fields(command)
	if len(parts) < 2 || parts[0] != "ssh" {
		_, _ = channel.Write([]byte("Error: Invalid command format. Use: ssh <device-fqdn>\r\n"))
		return
	}

	targetFQDN := parts[1]

	// Get device config
	device, deviceName, err := bs.config.Get().GetDeviceByFQDN(targetFQDN)
	if err != nil {
		_, _ = fmt.Fprintf(channel, "Error: %s\r\n", err)
		return
	}

	_, _ = fmt.Fprintf(channel, "Connecting to %s (%s)...\r\n", deviceName, device.Hostname)

	// Prompt for username
	_, _ = fmt.Fprintf(channel, "Username [%s]: ", defaultUsername)
	usernameInput, err := bs.readLine(channel)
	if err != nil {
		_, _ = fmt.Fprintf(channel, "Error reading username: %s\r\n", err)
		return
	}

	// Use default if empty
	username := strings.TrimSpace(usernameInput)
	if username == "" {
		username = defaultUsername
	}

	// Prompt for password
	_, _ = channel.Write([]byte("Password: "))
	password, err := bs.readPassword(channel)
	if err != nil {
		_, _ = fmt.Fprintf(channel, "\r\nError reading password: %s\r\n", err)
		return
	}
	_, _ = channel.Write([]byte("\r\n"))

	// Connect to target device
	bs.proxyToDevice(channel, device, username, password)
}

// readPassword reads password without echoing
func (bs *BastionServer) readPassword(channel ssh.Channel) (string, error) {
	var password []byte
	buf := make([]byte, 1)
	var lastChar byte

	for {
		n, err := channel.Read(buf)
		if err != nil {
			return "", err
		}
		if n == 0 {
			continue
		}

		char := buf[0]

		switch char {
		case '\r', '\n':
			return string(password), nil

		case 127, 8: // Backspace
			if len(password) > 0 {
				password = password[:len(password)-1]
			}

		case 3: // Ctrl+C
			return "", fmt.Errorf("interrupted")

		case '\\': // Backslash - might be escape prefix
			// Store but don't add yet, check if next char is escaped
			lastChar = char

		default:
			if char >= 32 && char < 127 {
				// If previous char was backslash and this is a special char,
				// skip the backslash (unescape)
				if lastChar == '\\' && (char == '!' || char == '$' || char == '`' || char == '"' || char == '\\') {
					// Don't add the backslash, just add this char
					password = append(password, char)
				} else {
					// Add pending backslash if any
					if lastChar == '\\' {
						password = append(password, lastChar)
					}
					password = append(password, char)
				}
				lastChar = 0
			}
		}
	}
}

// handleDirectTCPIP handles direct TCP/IP forwarding
func (bs *BastionServer) handleDirectTCPIP(_ *ssh.ServerConn, newChannel ssh.NewChannel) {
	// Parse direct-tcpip payload to get target address
	var payload struct {
		TargetAddr string
		TargetPort uint32
		OriginAddr string
		OriginPort uint32
	}

	if err := ssh.Unmarshal(newChannel.ExtraData(), &payload); err != nil {
		_ = newChannel.Reject(ssh.ConnectionFailed, "failed to parse forward data")
		return
	}

	logger.Log.Infof("Direct TCP/IP forward request to %s:%d", payload.TargetAddr, payload.TargetPort)

	// Resolve dial target: prefer device inventory, fall back to OS DNS only for
	// hosts explicitly listed in settings.allowed_external_targets.
	// This prevents authenticated users from using the bastion as an SSRF proxy
	// into arbitrary internal network addresses (e.g. the k8s API server).
	dialHost := payload.TargetAddr
	dialPort := int(payload.TargetPort)

	cfg := bs.config.Get()
	device, deviceName, lookupErr := cfg.GetDeviceByFQDN(payload.TargetAddr)
	if lookupErr == nil {
		// Inventory hit — route via the device's internal Kubernetes hostname.
		dialHost = device.Hostname
		dialPort = device.SSHPort
		logger.Log.Infof("Routing %s via inventory: %s:%d (device=%s)",
			payload.TargetAddr, dialHost, dialPort, deviceName)
	} else if cfg.IsExternalTargetAllowed(payload.TargetAddr) {
		// Not in inventory, but explicitly allowed — forward via OS DNS.
		logger.Log.Infof("Routing %s via OS DNS (external allowlist)", payload.TargetAddr)
	} else {
		// Neither in inventory nor allowlisted — reject to prevent SSRF.
		logger.Log.Warnf("Rejecting direct-tcpip to %s: not in inventory or allowed_external_targets",
			payload.TargetAddr)
		_ = newChannel.Reject(ssh.Prohibited, "target not permitted")
		return
	}

	channel, requests, err := newChannel.Accept()
	if err != nil {
		logger.Log.WithError(err).Error("Failed to accept channel")
		return
	}
	defer func() { _ = channel.Close() }()

	go ssh.DiscardRequests(requests)

	// Connect to resolved target
	targetConn, err := net.Dial("tcp", net.JoinHostPort(dialHost, strconv.Itoa(dialPort)))
	if err != nil {
		logger.Log.WithError(err).Errorf("Failed to connect to %s:%d", dialHost, dialPort)
		return
	}
	defer func() { _ = targetConn.Close() }()

	// Bidirectional copy
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		_, _ = io.Copy(channel, targetConn)
		wg.Done()
	}()

	go func() {
		_, _ = io.Copy(targetConn, channel)
		wg.Done()
	}()

	wg.Wait()
}

// proxyToDevice establishes connection to target device and proxies traffic
func (bs *BastionServer) proxyToDevice(clientChannel ssh.Channel, device *config.DeviceConfig, username, password string) {
	// Configure SSH client for target device
	// Support both password and keyboard-interactive authentication
	targetConfig := &ssh.ClientConfig{
		User: username,
		Auth: []ssh.AuthMethod{
			ssh.Password(password),
			ssh.KeyboardInteractive(func(user, instruction string, questions []string, echos []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range questions {
					answers[i] = password
				}
				return answers, nil
			}),
		},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	}

	// Connect to target device
	targetAddr := fmt.Sprintf("%s:%d", device.Hostname, device.SSHPort)
	targetConn, err := ssh.Dial("tcp", targetAddr, targetConfig)
	if err != nil {
		_, _ = fmt.Fprintf(clientChannel, "\nError: Failed to connect to device: %s\n", err)
		return
	}
	defer func() { _ = targetConn.Close() }()

	// Create session on target
	targetSession, err := targetConn.NewSession()
	if err != nil {
		_, _ = fmt.Fprintf(clientChannel, "\nError: Failed to create session: %s\n", err)
		return
	}
	defer func() { _ = targetSession.Close() }()

	// Setup I/O
	targetSession.Stdout = clientChannel
	targetSession.Stderr = clientChannel
	targetSession.Stdin = clientChannel

	// Request PTY
	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}

	if err := targetSession.RequestPty("xterm", 80, 40, modes); err != nil {
		_, _ = fmt.Fprintf(clientChannel, "\nError: Failed to request PTY: %s\n", err)
		return
	}

	// Start shell
	if err := targetSession.Shell(); err != nil {
		_, _ = fmt.Fprintf(clientChannel, "\nError: Failed to start shell: %s\n", err)
		return
	}

	// Wait for session to end
	_ = targetSession.Wait()
	_, _ = clientChannel.Write([]byte("\n\nConnection closed.\n"))
}

// proxyToDeviceWithPty establishes connection with proper PTY handling
func (bs *BastionServer) proxyToDeviceWithPty(clientChannel ssh.Channel, device *config.DeviceConfig, username, password string, termInfo *ptyRequestMsg, requests <-chan *ssh.Request) {
	// Configure SSH client for target device
	targetConfig := &ssh.ClientConfig{
		User: username,
		Auth: []ssh.AuthMethod{
			ssh.Password(password),
			ssh.KeyboardInteractive(func(user, instruction string, questions []string, echos []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range questions {
					answers[i] = password
				}
				return answers, nil
			}),
		},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	}

	// Connect to target device
	targetAddr := fmt.Sprintf("%s:%d", device.Hostname, device.SSHPort)
	targetConn, err := ssh.Dial("tcp", targetAddr, targetConfig)
	if err != nil {
		_, _ = fmt.Fprintf(clientChannel, "\nError: Failed to connect to device: %s\n", err)
		return
	}
	defer func() { _ = targetConn.Close() }()

	// Create session on target
	targetSession, err := targetConn.NewSession()
	if err != nil {
		_, _ = fmt.Fprintf(clientChannel, "\nError: Failed to create session: %s\n", err)
		return
	}
	defer func() { _ = targetSession.Close() }()

	// Setup I/O
	targetSession.Stdout = clientChannel
	targetSession.Stderr = clientChannel
	targetSession.Stdin = clientChannel

	// Request PTY with client's terminal size
	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}

	// Use client's terminal info
	term := termInfo.Term
	if term == "" {
		term = "xterm-256color"
	}
	cols := int(termInfo.Columns)
	if cols == 0 {
		cols = 80
	}
	rows := int(termInfo.Rows)
	if rows == 0 {
		rows = 24
	}

	if err := targetSession.RequestPty(term, rows, cols, modes); err != nil {
		_, _ = fmt.Fprintf(clientChannel, "\nError: Failed to request PTY: %s\n", err)
		return
	}

	// Handle window-change requests from client
	go func() {
		for req := range requests {
			if req.Type == "window-change" {
				var winChange windowChangeMsg
				if err := ssh.Unmarshal(req.Payload, &winChange); err == nil {
					// Send window-change to target session
					_ = targetSession.WindowChange(int(winChange.Rows), int(winChange.Columns))
				}
				if req.WantReply {
					_ = req.Reply(true, nil)
				}
			} else {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
			}
		}
	}()

	// Start shell
	if err := targetSession.Shell(); err != nil {
		_, _ = fmt.Fprintf(clientChannel, "\nError: Failed to start shell: %s\n", err)
		return
	}

	// Wait for session to end
	_ = targetSession.Wait()
	_, _ = clientChannel.Write([]byte("\n\nConnection closed.\n"))
}

// Stop stops the SSH bastion server
func (bs *BastionServer) Stop() error {
	if bs.watcher != nil {
		_ = bs.watcher.Close()
	}
	if bs.listener != nil {
		return bs.listener.Close()
	}
	return nil
}
