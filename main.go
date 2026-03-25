package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"

	htmltomd "github.com/JohannesKaufmann/html-to-markdown/v2"
)

type BrowserPage struct {
	Image    []byte `json:"image"`
	HtmlText string `json:"html_text"`
	URL      string `json:"url"`
	Error    string `json:"error,omitempty"`
}

type BrowserRequest struct {
	URL        string        `json:"url"`
	WaitTime   time.Duration `json:"wait_time,omitempty"`
	ResponseCh chan BrowserPage
}

type BrowserResponse struct {
	Image       string `json:"image_base64"`
	HtmlText    string `json:"html_text"`
	Markdown    string `json:"markdown,omitempty"`
	URL         string `json:"url"`
	Error       string `json:"error,omitempty"`
	ProcessedAt string `json:"processed_at"`
}

type BrowserPool struct {
	browser      *rod.Browser
	launcherURL  string
	mu           sync.RWMutex
	isHealthy    bool
	lastError    error
	requestCount int64
}

type BrowserService struct {
	pool      *BrowserPool
	requestCh chan BrowserRequest
	ctx       context.Context
	cancel    context.CancelFunc
}

func NewBrowserPool() (*BrowserPool, error) {
	// Launch browser once and reuse the launcher URL
	launcherURL := launcher.New().
		Headless(false).
		Devtools(true).
		Set("disable-web-security").
		Set("disable-features", "VizDisplayCompositor").
		MustLaunch()

	// Connect to the browser
	browser := rod.New().ControlURL(launcherURL)
	err := browser.Connect()
	if err != nil {
		return nil, fmt.Errorf("failed to connect to browser: %w", err)
	}

	pool := &BrowserPool{
		browser:     browser,
		launcherURL: launcherURL,
		isHealthy:   true,
	}

	// Test the connection
	if err := pool.healthCheck(); err != nil {
		return nil, fmt.Errorf("browser health check failed: %w", err)
	}

	log.Println("Browser pool initialized successfully")
	return pool, nil
}

func (bp *BrowserPool) healthCheck() error {
	bp.mu.Lock()
	defer bp.mu.Unlock()

	// Simple health check - try to get browser version
	_, err := bp.browser.Version()
	if err != nil {
		bp.isHealthy = false
		bp.lastError = err
		return err
	}

	bp.isHealthy = true
	bp.lastError = nil
	return nil
}

func (bp *BrowserPool) reconnect() error {
	bp.mu.Lock()
	defer bp.mu.Unlock()

	log.Println("Attempting to reconnect to browser...")

	// Close existing connection if it exists
	if bp.browser != nil {
		bp.browser.Close()
	}

	// Create new browser connection to same launcher
	bp.browser = rod.New().ControlURL(bp.launcherURL)
	err := bp.browser.Connect()
	if err != nil {
		bp.isHealthy = false
		bp.lastError = err
		return fmt.Errorf("failed to reconnect: %w", err)
	}

	bp.isHealthy = true
	bp.lastError = nil
	log.Println("Browser reconnected successfully")
	return nil
}

func (bp *BrowserPool) ProcessPage(url string, waitTime time.Duration) BrowserPage {
	bp.mu.Lock()
	defer bp.mu.Unlock()

	bp.requestCount++
	reqID := bp.requestCount

	log.Printf("Processing request #%d for URL: %s", reqID, url)

	if waitTime == 0 {
		waitTime = 5 * time.Second
	}

	// Health check before processing
	if !bp.isHealthy {
		if err := bp.reconnect(); err != nil {
			return BrowserPage{
				URL:   url,
				Error: fmt.Sprintf("browser unavailable: %v", err),
			}
		}
	}

	// Create a new page for this request
	page := bp.browser.MustPage(url)

	// Ensure page is closed when done
	defer func() {
		if err := page.Close(); err != nil {
			log.Printf("Warning: failed to close page for request #%d: %v", reqID, err)
		}
	}()

	// Wait for page load
	err := page.WaitLoad()
	if err != nil {
		log.Printf("Failed to wait for load for request #%d: %v", reqID, err)
		return BrowserPage{
			URL:   url,
			Error: fmt.Sprintf("failed to wait for load: %v", err),
		}
	}

	// Wait for stability
	page.WaitIdle(time.Second)
	time.Sleep(waitTime)

	// Get HTML content
	el, err := page.Element("html")
	if err != nil {
		log.Printf("Failed to find html element for request #%d: %v", reqID, err)
		return BrowserPage{
			URL:   url,
			Error: fmt.Sprintf("failed to find html element: %v", err),
		}
	}

	htmlText, err := el.HTML()
	if err != nil {
		log.Printf("Failed to get HTML for request #%d: %v", reqID, err)
		return BrowserPage{
			URL:   url,
			Error: fmt.Sprintf("failed to get HTML: %v", err),
		}
	}

	// Take screenshot
	bytes, err := page.Screenshot(true, nil)
	if err != nil {
		log.Printf("Failed to take screenshot for request #%d: %v", reqID, err)
		return BrowserPage{
			URL:      url,
			HtmlText: htmlText,
			Error:    fmt.Sprintf("failed to take screenshot: %v", err),
		}
	}

	log.Printf("Successfully processed request #%d", reqID)
	return BrowserPage{
		Image:    bytes,
		HtmlText: htmlText,
		URL:      url,
	}
}

func (bp *BrowserPool) Close() {
	bp.mu.Lock()
	defer bp.mu.Unlock()

	if bp.browser != nil {
		bp.browser.Close()
	}
}

func (bp *BrowserPool) GetStats() map[string]any {
	bp.mu.RLock()
	defer bp.mu.RUnlock()

	stats := map[string]any{
		"healthy":       bp.isHealthy,
		"request_count": bp.requestCount,
	}

	if bp.lastError != nil {
		stats["last_error"] = bp.lastError.Error()
	}

	return stats
}

func NewBrowserService() (*BrowserService, error) {
	pool, err := NewBrowserPool()
	if err != nil {
		return nil, fmt.Errorf("failed to create browser pool: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	service := &BrowserService{
		pool:      pool,
		requestCh: make(chan BrowserRequest, 100),
		ctx:       ctx,
		cancel:    cancel,
	}

	// Start the worker goroutine
	go service.worker()

	return service, nil
}

func (s *BrowserService) worker() {
	log.Println("Browser worker started")

	for {
		select {
		case <-s.ctx.Done():
			log.Println("Browser worker shutting down")
			return
		case req := <-s.requestCh:
			// Process the request
			result := s.pool.ProcessPage(req.URL, req.WaitTime)

			// Send response back through the response channel
			select {
			case req.ResponseCh <- result:
				// Response sent successfully
			case <-time.After(30 * time.Second):
				log.Printf("Timeout sending response for URL: %s", req.URL)
			}
		}
	}
}

func (s *BrowserService) ProcessURL(url string, waitTime time.Duration) (BrowserPage, error) {
	responseCh := make(chan BrowserPage, 1)

	req := BrowserRequest{
		URL:        url,
		WaitTime:   waitTime,
		ResponseCh: responseCh,
	}

	// Send request to worker
	select {
	case s.requestCh <- req:
		// Request sent successfully
	case <-time.After(10 * time.Second):
		return BrowserPage{}, fmt.Errorf("timeout sending request to browser worker")
	}

	// Wait for response
	select {
	case result := <-responseCh:
		return result, nil
	case <-time.After(120 * time.Second): // Increased timeout
		return BrowserPage{}, fmt.Errorf("timeout waiting for browser response")
	}
}

func (s *BrowserService) Close() {
	s.cancel()
	s.pool.Close()
}

// HTTP Handlers
func (s *BrowserService) handleBrowse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var requestData struct {
		URL      string `json:"url"`
		WaitTime int    `json:"wait_time_seconds,omitempty"`
		Format   string `json:"format,omitempty"`
	}

	if err := json.NewDecoder(r.Body).Decode(&requestData); err != nil {
		http.Error(w, fmt.Sprintf("Invalid JSON: %v", err), http.StatusBadRequest)
		return
	}

	if requestData.URL == "" {
		http.Error(w, "URL is required", http.StatusBadRequest)
		return
	}

	waitTime := time.Duration(requestData.WaitTime) * time.Second
	if waitTime == 0 {
		waitTime = 5 * time.Second
	}

	result, err := s.ProcessURL(requestData.URL, waitTime)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to process URL: %v", err), http.StatusInternalServerError)
		return
	}

	// Convert image bytes to base64 for JSON response
	response := BrowserResponse{
		Image:       base64.StdEncoding.EncodeToString(result.Image),
		HtmlText:    result.HtmlText,
		URL:         result.URL,
		Error:       result.Error,
		ProcessedAt: time.Now().Format(time.RFC3339),
	}

	// Convert HTML to markdown if requested
	if requestData.Format == "markdown" && result.HtmlText != "" {
		md, err := htmltomd.ConvertString(result.HtmlText)
		if err != nil {
			log.Printf("Markdown conversion failed: %v", err)
		} else {
			response.Markdown = md
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("Error encoding response: %v", err)
	}
}

func (s *BrowserService) handleHealth(w http.ResponseWriter, r *http.Request) {
	stats := s.pool.GetStats()
	stats["status"] = "healthy"
	stats["time"] = time.Now().Format(time.RFC3339)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(stats)
}

func (s *BrowserService) handleStats(w http.ResponseWriter, r *http.Request) {
	stats := s.pool.GetStats()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(stats)
}

func main() {
	service, err := NewBrowserService()
	if err != nil {
		log.Fatalf("Failed to create browser service: %v", err)
	}
	defer service.Close()

	// Setup HTTP routes
	http.HandleFunc("/browse", service.handleBrowse)
	http.HandleFunc("/health", service.handleHealth)
	http.HandleFunc("/stats", service.handleStats)

	// Test interface
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			fmt.Fprintf(w, `<!DOCTYPE html>
<html>
<head>
	<title>Browser Service API</title>
	<style>
		body { font-family: Arial, sans-serif; margin: 40px; }
		input[type="url"] { width: 400px; padding: 8px; }
		input[type="number"] { width: 80px; padding: 8px; }
		button { padding: 8px 16px; background: #007cba; color: white; border: none; cursor: pointer; }
		button:hover { background: #005a87; }
		#result { margin-top: 20px; padding: 20px; background: #f5f5f5; border-radius: 4px; }
		pre { white-space: pre-wrap; word-wrap: break-word; max-height: 400px; overflow-y: auto; }
		#screenshotImage { max-width: 100%%; height: auto; border: 1px solid #ccc; border-radius: 4px; margin-top: 10px; }
	</style>
</head>
<body>
	<h1>Browser Service API</h1>
	<p><strong>POST /browse</strong> - JSON: {"url": "https://example.com", "wait_time_seconds": 5}</p>
	<p><strong>GET /health</strong> - Health check with stats</p>
	<p><strong>GET /stats</strong> - Browser pool statistics</p>
	
	<h2>Test Interface</h2>
	<form id="testForm">
		<input type="url" id="urlInput" placeholder="https://example.com" required>
		<input type="number" id="waitInput" placeholder="5" min="1" max="30" value="5">
		<button type="submit">Browse</button>
		<button type="button" onclick="loadStats()">Load Stats</button>
	</form>
	
	<div id="result"></div>

	<script>
		document.getElementById('testForm').addEventListener('submit', async (e) => {
			e.preventDefault();
			const url = document.getElementById('urlInput').value;
			const wait = document.getElementById('waitInput').value;
			
			document.getElementById('result').innerHTML = '<p>Processing...</p>';
			
			try {
				const response = await fetch('/browse', {
					method: 'POST',
					headers: {'Content-Type': 'application/json'},
					body: JSON.stringify({url, wait_time_seconds: parseInt(wait)})
				});
				const result = await response.json();
				
				// Create display result without truncating image data
				const displayResult = {...result};
				let imageHtml = '';
				
				// If there's image data, create an img element and truncate for JSON display
				if (displayResult.image_base64) {
					imageHtml = '<img id="screenshotImage" src="data:image/png;base64,' + displayResult.image_base64 + '" alt="Screenshot">';
					displayResult.image_base64 = displayResult.image_base64.substring(0, 100) + '... [truncated]';
				}
				
				document.getElementById('result').innerHTML = 
					'<h3>Result:</h3>' +
					'<pre>' + JSON.stringify(displayResult, null, 2) + '</pre>' +
					imageHtml;
					
			} catch (error) {
				document.getElementById('result').innerHTML = '<h3>Error:</h3><pre>' + error.message + '</pre>';
			}
		});

		async function loadStats() {
			try {
				const response = await fetch('/stats');
				const stats = await response.json();
				document.getElementById('result').innerHTML = '<h3>Stats:</h3><pre>' + JSON.stringify(stats, null, 2) + '</pre>';
			} catch (error) {
				document.getElementById('result').innerHTML = '<h3>Error:</h3><pre>' + error.message + '</pre>';
			}
		}
	</script>
</body>
</html>`)
		} else {
			http.NotFound(w, r)
		}
	})
	port := "8080"
	log.Printf("Starting browser service on port %s", port)
	log.Printf("Browser pool initialized with visible Chrome + DevTools")
	log.Printf("API endpoints:")
	log.Printf("  POST /browse - Process a URL")
	log.Printf("  GET /health - Health check with stats")
	log.Printf("  GET /stats - Browser pool statistics")
	log.Printf("  GET / - Test interface")

	if err := http.ListenAndServe(":"+port, nil); err != nil {
		log.Fatalf("Server failed to start: %v", err)
	}
}
