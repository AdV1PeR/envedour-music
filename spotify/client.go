package spotify

import (
	"bytes"
	"context"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

var SpotifyError = errors.New("spotify error")

type SpotifyClient struct {
	// mu guards all token/cookie state: telebot dispatches handlers
	// concurrently, and concurrent map writes on c.cookies are fatal.
	mu             sync.Mutex
	client         *http.Client
	accessToken    string
	clientToken    string
	clientID       string
	deviceID       string
	clientVersion  string
	tokenExpiresAt time.Time
	cookies        map[string]string
}

func NewSpotifyClient() *SpotifyClient {
	return &SpotifyClient{
		client:  &http.Client{Timeout: 30 * time.Second},
		cookies: make(map[string]string),
	}
}

func envDefault(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

func envDefaultInt(name string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n != 0 {
			return n
		}
	}
	return fallback
}

func (c *SpotifyClient) getTOTPSecret() (int, []byte) {
	// Spotify rotates these reverse-engineered constants; an operator can
	// override them without a rebuild via SPOTIFY_TOTP_VERSION (int) and
	// SPOTIFY_TOTP_SECRET (hex-encoded bytes).
	if v := strings.TrimSpace(os.Getenv("SPOTIFY_TOTP_VERSION")); v != "" {
		if version, verErr := strconv.Atoi(v); verErr == nil {
			if hexSecret := strings.TrimSpace(os.Getenv("SPOTIFY_TOTP_SECRET")); hexSecret != "" {
				if decoded, decErr := hex.DecodeString(hexSecret); decErr == nil && len(decoded) > 0 {
					return version, decoded
				}
			}
		}
	}
	secrets := map[int][]byte{
		59: {123, 105, 79, 70, 110, 59, 52, 125, 60, 49, 80, 70, 89, 75, 80, 86, 63, 53, 123, 37, 117, 49, 52, 93, 77, 62, 47, 86, 48, 104, 68, 72},
		60: {79, 109, 69, 123, 90, 65, 46, 74, 94, 34, 58, 48, 70, 71, 92, 85, 122, 63, 91, 64, 87, 87},
		61: {44, 55, 47, 42, 70, 40, 34, 114, 76, 74, 50, 111, 120, 97, 75, 76, 94, 102, 43, 69, 49, 120, 118, 80, 64, 78},
	}

	version := 61
	secretList := secrets[version]
	return version, secretList
}

func (c *SpotifyClient) generateTOTP() (string, int, error) {
	version, secretList := c.getTOTPSecret()

	transformed := make([]byte, len(secretList))
	for i, b := range secretList {
		transformed[i] = b ^ byte((i%33)+9)
	}

	var joined strings.Builder
	for _, b := range transformed {
		joined.WriteString(strconv.Itoa(int(b)))
	}

	hexStr := hex.EncodeToString([]byte(joined.String()))
	hexBytes, err := hex.DecodeString(hexStr)
	if err != nil {
		return "", 0, err
	}

	secret := base32Encode(hexBytes)
	secret = strings.TrimRight(secret, "=")

	key, err := otp.NewKeyFromURL(fmt.Sprintf("otpauth://totp/secret?secret=%s", secret))
	if err != nil {
		return "", 0, err
	}

	// Adjust time if needed, but Envedour Music uses generic time.Now()
	totpCode, err := totp.GenerateCode(key.Secret(), time.Now())
	if err != nil {
		return "", 0, err
	}

	return totpCode, version, nil
}

func base32Encode(data []byte) string {
	b32 := base32.StdEncoding.WithPadding(base32.NoPadding)
	return b32.EncodeToString(data)
}

func (c *SpotifyClient) getAccessToken() error {
	totpCode, version, err := c.generateTOTP()
	if err != nil {
		return err
	}

	req, err := http.NewRequest("GET", "https://open.spotify.com/api/token", nil)
	if err != nil {
		return err
	}

	q := req.URL.Query()
	q.Add("reason", "init")
	q.Add("productType", "web-player")
	q.Add("totp", totpCode)
	q.Add("totpVer", strconv.Itoa(version))
	q.Add("totpServer", totpCode)
	req.URL.RawQuery = q.Encode()

	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")
	req.Header.Set("Content-Type", "application/json;charset=UTF-8")

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return fmt.Errorf("%w: access token request failed: HTTP %d", SpotifyError, resp.StatusCode)
	}

	var data map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return err
	}

	c.accessToken = getString(data, "accessToken")
	c.clientID = getString(data, "clientId")

	for _, cookie := range resp.Cookies() {
		if cookie.Name == "sp_t" {
			c.deviceID = cookie.Value
		}
		c.cookies[cookie.Name] = cookie.Value
	}

	return nil
}

func (c *SpotifyClient) getSessionInfo() error {
	req, err := http.NewRequest("GET", "https://open.spotify.com", nil)
	if err != nil {
		return err
	}

	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")

	for name, value := range c.cookies {
		req.AddCookie(&http.Cookie{Name: name, Value: value})
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return fmt.Errorf("%w: session initialization failed: HTTP %d", SpotifyError, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	re := regexp.MustCompile(`<script id="appServerConfig" type="text/plain">([^<]+)</script>`)
	matches := re.FindStringSubmatch(string(body))
	if len(matches) > 1 {
		decoded, err := base64.StdEncoding.DecodeString(matches[1])
		if err == nil {
			var cfg map[string]interface{}
			if json.Unmarshal(decoded, &cfg) == nil {
				c.clientVersion = getString(cfg, "clientVersion")
			}
		}
	}

	// Fallback if clientVersion not found in updated Spotify UI
	if c.clientVersion == "" {
		c.clientVersion = "1.2.36.959.gc3b2bf18" // Fallback to a known recent version
	}

	for _, cookie := range resp.Cookies() {
		if cookie.Name == "sp_t" {
			c.deviceID = cookie.Value
		}
		c.cookies[cookie.Name] = cookie.Value
	}

	return nil
}

func (c *SpotifyClient) getClientToken() error {
	if c.clientID == "" || c.deviceID == "" || c.clientVersion == "" {
		// Try to initialize basics if missing
		if err := c.getSessionInfo(); err != nil {
			return err
		}
		if err := c.getAccessToken(); err != nil {
			return err
		}
	}

	payload := map[string]interface{}{
		"client_data": map[string]interface{}{
			"client_version": c.clientVersion,
			"client_id":      c.clientID,
			"js_sdk_data": map[string]interface{}{
				"device_brand": "unknown",
				"device_model": "unknown",
				"os":           "windows",
				"os_version":   "NT 10.0",
				"device_id":    c.deviceID,
				"device_type":  "computer",
			},
		},
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequest("POST", "https://clienttoken.spotify.com/v1/clienttoken", bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}

	req.Header.Set("Authority", "clienttoken.spotify.com")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return fmt.Errorf("%w: client token request failed: HTTP %d", SpotifyError, resp.StatusCode)
	}

	var data map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return err
	}

	if getString(data, "response_type") != "RESPONSE_GRANTED_TOKEN_RESPONSE" {
		return fmt.Errorf("%w: invalid client token response type", SpotifyError)
	}

	grantedToken := getMap(data, "granted_token")
	c.clientToken = getString(grantedToken, "token")

	return nil
}

// ensureAuth guarantees valid tokens while avoiding the full 3-request
// handshake on every track: web tokens live for about an hour, so they are
// reused until shortly before expiry.
func (c *SpotifyClient) ensureAuth() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.accessToken != "" && c.clientToken != "" && time.Now().Before(c.tokenExpiresAt) {
		return nil
	}
	if err := c.initializeLocked(); err != nil {
		return err
	}
	c.tokenExpiresAt = time.Now().Add(55 * time.Minute)
	return nil
}

// initializeLocked performs the full handshake. Callers must hold c.mu.
func (c *SpotifyClient) initializeLocked() error {
	if err := c.getSessionInfo(); err != nil {
		return err
	}
	if err := c.getAccessToken(); err != nil {
		return err
	}
	// Small delay to be safe
	time.Sleep(500 * time.Millisecond)
	return c.getClientToken()
}

func (c *SpotifyClient) Initialize() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.initializeLocked(); err != nil {
		return err
	}
	c.tokenExpiresAt = time.Now().Add(55 * time.Minute)
	return nil
}

// Query runs a pathfinder query with resilience: stale tokens trigger a
// re-authentication, transient network failures and 5xx responses are
// retried with a short backoff (the box rides on a phone-tethered uplink).
func (c *SpotifyClient) Query(payload map[string]interface{}) (map[string]interface{}, error) {
	var result map[string]interface{}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 2 * time.Second)
		}
		result, lastErr = c.queryOnce(payload)
		if lastErr == nil {
			return result, nil
		}
		if isAuthError(lastErr) {
			// The token can expire or be revoked server-side before the
			// local expiry estimate: force a fresh handshake and retry.
			if err := c.Initialize(); err != nil {
				return nil, err
			}
			log.Printf("spotify: re-authenticated after an auth error, retrying the query")
			continue
		}
		if !isTransientError(lastErr) {
			return nil, lastErr
		}
		log.Printf("spotify: transient query error (attempt %d/3): %v", attempt+1, lastErr)
	}
	return nil, lastErr
}

func isAuthError(err error) bool {
	if !errors.Is(err, SpotifyError) {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "401") || strings.Contains(message, "403")
}

// isTransientError reports network-level failures (timeouts, connection
// errors) and 5xx responses worth retrying.
func isTransientError(err error) bool {
	if isAuthError(err) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		// Connection refused, reset, DNS blip, ... — but not a caller
		// cancellation, which must propagate immediately.
		return !errors.Is(err, context.Canceled)
	}
	if errors.Is(err, SpotifyError) {
		message := err.Error()
		return strings.Contains(message, "HTTP 5") // 500-599 from the API
	}
	return false
}

func (c *SpotifyClient) queryOnce(payload map[string]interface{}) (map[string]interface{}, error) {
	if err := c.ensureAuth(); err != nil {
		return nil, err
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	authHeader := c.accessToken
	tokenHeader := c.clientToken
	appVersion := c.clientVersion
	c.mu.Unlock()

	req, err := http.NewRequest("POST", "https://api-partner.spotify.com/pathfinder/v2/query", bytes.NewBuffer(jsonData))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+authHeader)
	req.Header.Set("Client-Token", tokenHeader)
	req.Header.Set("Spotify-App-Version", appVersion)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != 200 {
		errorText := string(body)
		if len(errorText) > 200 {
			errorText = errorText[:200]
		}
		return nil, fmt.Errorf("%w: API query failed: HTTP %d | %s", SpotifyError, resp.StatusCode, errorText)
	}

	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, err
	}

	return result, nil
}

// GetMetadata fetches metadata for a Spotify track URL
func (c *SpotifyClient) GetMetadata(spotifyURL string) (map[string]interface{}, error) {
	// Extract ID from URL
	parts := strings.Split(spotifyURL, "/track/")
	if len(parts) < 2 {
		return nil, fmt.Errorf("invalid spotify URL")
	}
	spotifyID := strings.Split(parts[1], "?")[0]

	if err := c.ensureAuth(); err != nil {
		return nil, err
	}

	payload := map[string]interface{}{
		"variables": map[string]interface{}{
			"uri": fmt.Sprintf("spotify:track:%s", spotifyID),
		},
		"operationName": "getTrack",
		"extensions": map[string]interface{}{
			"persistedQuery": map[string]interface{}{
				"version":    1,
				"sha256Hash": "612585ae06ba435ad26369870deaae23b5c8800a256cd8a57e08eddc25a37294",
			},
		},
	}

	data, err := c.Query(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to query track: %w", err)
	}

	// Fetch album details if needed (simplified: skipping extra album fetch for now as track data usually has enough)
	// Envedour Music does an extra fetch if album info is missing, but usually trackUnion has albumOfTrack.

	return FilterTrack(data), nil
}

func FilterTrack(data map[string]interface{}) map[string]interface{} {
	dataMap := getMap(data, "data")
	trackData := getMap(dataMap, "trackUnion")
	if len(trackData) == 0 {
		return make(map[string]interface{})
	}

	artists := extractArtists(getMap(trackData, "artists"))

	// Fallback artists logic omitted for brevity, usually artists field is populated

	albumData := getMap(trackData, "albumOfTrack")

	dateInfo := getMap(albumData, "date")
	releaseDate := getString(dateInfo, "isoString")
	if releaseDate == "" && len(dateInfo) > 0 {
		yearStr := getString(dateInfo, "year")
		if yearStr != "" {
			releaseDate = yearStr
		}
	}

	cover := extractCoverImage(getMap(trackData, "visualIdentity"))
	if cover == nil && len(albumData) > 0 {
		cover = extractCoverImage(getMap(albumData, "coverArt"))
	}

	artistNames := []string{}
	for _, artist := range artists {
		artistNames = append(artistNames, getString(artist, "name"))
	}
	artistsString := strings.Join(artistNames, ", ")

	filtered := map[string]interface{}{
		"id":           getString(trackData, "id"),
		"name":         getString(trackData, "name"),
		"artists":      artistsString,
		"album":        getString(albumData, "name"),
		"album_artist": artistsString, // Simplified
		"release_date": releaseDate,
		"track_number": int(getFloat64(trackData, "trackNumber")),
		"disc_number":  int(getFloat64(trackData, "discNumber")),
		"duration":     trackDurationMs(trackData),
		"cover_url":    cover,
	}

	// Try to get max quality cover
	if coverMap, ok := cover.(map[string]interface{}); ok {
		if big, ok := coverMap["large"].(string); ok {
			filtered["cover_url"] = big
		} else if med, ok := coverMap["medium"].(string); ok {
			filtered["cover_url"] = med
		}
	} else if coverStr, ok := cover.(string); ok {
		filtered["cover_url"] = coverStr
	}

	if isrc := extractISRC(trackData); isrc != "" {
		filtered["isrc"] = isrc
	}

	return filtered
}

var isrcPattern = regexp.MustCompile(`\b([A-Z]{2}[A-Z0-9]{3}\d{7})\b`)

func extractISRC(trackData map[string]interface{}) string {
	for _, key := range []string{"isrc", "uri"} {
		if match := firstISRCMatch(getString(trackData, key)); match != "" {
			return match
		}
	}

	for _, nestedKey := range []string{"contentRating", "externalId", "externalIds"} {
		nested := getMap(trackData, nestedKey)
		if match := firstISRCMatch(getString(nested, "isrc")); match != "" {
			return match
		}
	}

	return ""
}

func firstISRCMatch(value string) string {
	match := isrcPattern.FindStringSubmatch(strings.ToUpper(value))
	if len(match) < 2 {
		return ""
	}
	return strings.TrimSpace(match[1])
}

const (
	spotifyGIDMetadataURL = "https://spclient.wg.spotify.com/metadata/4/%s/%s?market=from_token"
	spotifyBase62Alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
)

func spotifyEntityIDToGID(entityID string) (string, error) {
	if entityID == "" {
		return "", fmt.Errorf("entity ID is empty")
	}

	value := new(big.Int)
	base := big.NewInt(62)

	for _, char := range entityID {
		index := strings.IndexRune(spotifyBase62Alphabet, char)
		if index < 0 {
			return "", fmt.Errorf("invalid base62 character: %q", string(char))
		}
		value.Mul(value, base)
		value.Add(value, big.NewInt(int64(index)))
	}

	hexValue := value.Text(16)
	if len(hexValue) < 32 {
		hexValue = strings.Repeat("0", 32-len(hexValue)) + hexValue
	}
	return hexValue, nil
}

var (
	spotifyMetadataTOTPSecret  = envDefault("SPOTIFY_METADATA_TOTP_SECRET", "GM3TMMJTGYZTQNZVGM4DINJZHA4TGOBYGMZTCMRTGEYDSMJRHE4TEOBUG4YTCMRUGQ4DQOJUGQYTAMRRGA2TCMJSHE3TCMBY")
	spotifyMetadataTOTPVersion = envDefaultInt("SPOTIFY_METADATA_TOTP_VERSION", 61)
)

func (c *SpotifyClient) metadataAccessToken() (string, error) {
	// The metadata endpoint accepts the same web token the queries use; reuse
	// it instead of minting a fresh one for every track.
	c.mu.Lock()
	token := c.accessToken
	expires := c.tokenExpiresAt
	c.mu.Unlock()
	if token != "" && time.Now().Before(expires) {
		return token, nil
	}

	key, err := otp.NewKeyFromURL(fmt.Sprintf("otpauth://totp/secret?secret=%s", spotifyMetadataTOTPSecret))
	if err != nil {
		return "", err
	}
	totpCode, err := totp.GenerateCode(key.Secret(), time.Now())
	if err != nil {
		return "", err
	}

	req, err := http.NewRequest(http.MethodGet, "https://open.spotify.com/api/token", nil)
	if err != nil {
		return "", err
	}
	q := req.URL.Query()
	q.Add("reason", "init")
	q.Add("productType", "web-player")
	q.Add("totp", totpCode)
	q.Add("totpVer", strconv.Itoa(spotifyMetadataTOTPVersion))
	q.Add("totpServer", totpCode)
	req.URL.RawQuery = q.Encode()
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36")

	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return "", fmt.Errorf("%w: metadata token request failed: HTTP %d", SpotifyError, resp.StatusCode)
	}

	var data map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return "", err
	}
	fresh := getString(data, "accessToken")
	if fresh == "" {
		return "", fmt.Errorf("%w: metadata access token missing", SpotifyError)
	}
	return fresh, nil
}

func (c *SpotifyClient) GetISRC(trackID string) (string, error) {
	facts, err := c.GetTrackFacts(trackID)
	if err != nil {
		return "", err
	}
	if facts.ISRC == "" {
		return "", fmt.Errorf("ISRC not found for track %s", trackID)
	}
	return facts.ISRC, nil
}

// TrackFacts holds the raw catalog facts the gid metadata endpoint returns.
type TrackFacts struct {
	Name       string
	Artist     string
	DurationMs int64
	ISRC       string
}

// GetTrackFacts queries the spclient metadata endpoint for a track. It is the
// robust fallback when the GraphQL getTrack response comes back incomplete
// (missing artist or duration).
func (c *SpotifyClient) GetTrackFacts(trackID string) (TrackFacts, error) {
	trackID = strings.TrimSpace(trackID)
	if trackID == "" {
		return TrackFacts{}, fmt.Errorf("track id is required")
	}

	gid, err := spotifyEntityIDToGID(trackID)
	if err != nil {
		return TrackFacts{}, err
	}

	accessToken, err := c.metadataAccessToken()
	if err != nil {
		return TrackFacts{}, err
	}

	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf(spotifyGIDMetadataURL, "track", gid), nil)
	if err != nil {
		return TrackFacts{}, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36")

	resp, err := c.client.Do(req)
	if err != nil {
		return TrackFacts{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return TrackFacts{}, err
	}
	if resp.StatusCode != 200 {
		preview := strings.TrimSpace(string(body))
		if len(preview) > 200 {
			preview = preview[:200]
		}
		return TrackFacts{}, fmt.Errorf("%w: metadata request failed: HTTP %d %s", SpotifyError, resp.StatusCode, preview)
	}

	var track struct {
		Name     string `json:"name"`
		Duration int64  `json:"duration"`
		Artist   []struct {
			Name string `json:"name"`
		} `json:"artist"`
		ExternalID []struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		} `json:"external_id"`
	}
	if err := json.Unmarshal(body, &track); err != nil {
		return TrackFacts{}, err
	}

	facts := TrackFacts{
		Name:       strings.TrimSpace(track.Name),
		DurationMs: track.Duration,
	}
	var artists []string
	for _, a := range track.Artist {
		if name := strings.TrimSpace(a.Name); name != "" {
			artists = append(artists, name)
		}
	}
	facts.Artist = strings.Join(artists, ", ")

	for _, externalID := range track.ExternalID {
		if strings.EqualFold(externalID.Type, "isrc") {
			if isrc := firstISRCMatch(externalID.ID); isrc != "" {
				facts.ISRC = isrc
				break
			}
		}
	}
	if facts.ISRC == "" {
		facts.ISRC = firstISRCMatch(string(body))
	}

	return facts, nil
}

func extractCoverImage(coverData map[string]interface{}) interface{} {
	if coverData == nil || len(coverData) == 0 {
		return nil
	}

	var sources []interface{}
	if srcs, ok := coverData["sources"].([]interface{}); ok {
		sources = srcs
	}

	if sources == nil || len(sources) == 0 {
		return nil
	}

	type sourceInfo struct {
		url   string
		width float64
	}

	filteredSources := []sourceInfo{}
	for _, s := range sources {
		sMap, ok := s.(map[string]interface{})
		if !ok {
			continue
		}
		url := getString(sMap, "url")
		width := getFloat64(sMap, "width")
		if width == 0 {
			width = getFloat64(sMap, "maxWidth")
		}
		filteredSources = append(filteredSources, sourceInfo{url: url, width: width})
	}

	if len(filteredSources) == 0 {
		return nil
	}

	sort.Slice(filteredSources, func(i, j int) bool {
		return filteredSources[i].width < filteredSources[j].width
	})

	// Return largest
	return filteredSources[len(filteredSources)-1].url
}

// Check spotfetch.go for helper functions
func getString(m map[string]interface{}, key string) string {
	if val, ok := m[key].(string); ok {
		return val
	}
	return ""
}

func getMap(m map[string]interface{}, key string) map[string]interface{} {
	if val, ok := m[key].(map[string]interface{}); ok {
		return val
	}
	return make(map[string]interface{})
}

func getSlice(m map[string]interface{}, key string) []interface{} {
	if val, ok := m[key].([]interface{}); ok {
		return val
	}
	return nil
}

func getFloat64(m map[string]interface{}, key string) float64 {
	if val, ok := m[key].(float64); ok {
		return val
	}
	return 0
}

// trackDurationMs reads the track length from any of the shapes the Spotify
// API has used: duration.totalMilliseconds, a plain duration number, or
// duration.milliseconds.
func trackDurationMs(trackData map[string]interface{}) float64 {
	if duration := getMap(trackData, "duration"); len(duration) > 0 {
		if ms := getFloat64(duration, "totalMilliseconds"); ms > 0 {
			return ms
		}
		if ms := getFloat64(duration, "milliseconds"); ms > 0 {
			return ms
		}
	}
	if ms := getFloat64(trackData, "duration"); ms > 0 {
		return ms
	}
	return 0
}

func extractArtists(artistsData map[string]interface{}) []map[string]interface{} {
	items := getSlice(artistsData, "items")
	if items == nil {
		return []map[string]interface{}{}
	}

	artists := []map[string]interface{}{}
	for _, item := range items {
		itemMap, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		// The GraphQL shape is items[].profile.name; fall back to items[].name
		// and items[].data.profile.name for alternate API versions.
		profile := getMap(itemMap, "profile")
		name := getString(profile, "name")
		if name == "" {
			name = getString(itemMap, "name")
		}
		if name == "" {
			name = getString(getMap(getMap(itemMap, "data"), "profile"), "name")
		}
		artistInfo := map[string]interface{}{
			"name": name,
		}
		artists = append(artists, artistInfo)
	}
	return artists
}

// SearchResult represents a simplified search result
type SearchResult struct {
	ID         string
	Name       string
	Artists    string
	Album      string
	Duration   string
	CoverURL   string
	IsExplicit bool
}

// Search searches Spotify for tracks
func (c *SpotifyClient) Search(query string, offset int) ([]SearchResult, error) {
	if err := c.ensureAuth(); err != nil {
		return nil, err
	}

	payload := map[string]interface{}{
		"variables": map[string]interface{}{
			"searchTerm":                    query,
			"offset":                        offset,
			"limit":                         10, // Limit to 10 for inline results
			"numberOfTopResults":            5,
			"includeAudiobooks":             false,
			"includeArtistHasConcertsField": false,
			"includePreReleases":            false,
			"includeAuthors":                false,
		},
		"operationName": "searchDesktop",
		"extensions": map[string]interface{}{
			"persistedQuery": map[string]interface{}{
				"version":    1,
				"sha256Hash": "fcad5a3e0d5af727fb76966f06971c19cfa2275e6ff7671196753e008611873c",
			},
		},
	}

	data, err := c.Query(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to query search: %w", err)
	}

	// Filter Search manually here since specific FilterSearch function is huge
	// We only care about Tracks for this bot for now

	results := []SearchResult{}

	dataMap := getMap(data, "data")
	searchData := getMap(dataMap, "searchV2")
	tracksData := getMap(searchData, "tracksV2")
	trackItems := getSlice(tracksData, "items")

	if trackItems != nil {
		for _, item := range trackItems {
			itemMap, ok := item.(map[string]interface{})
			if !ok {
				continue
			}

			trackData := getMap(itemMap, "item")
			track := getMap(trackData, "data")
			if len(track) == 0 {
				continue
			}

			id := getString(track, "id")
			name := getString(track, "name")

			// Artists
			artistsData := getMap(track, "artists")
			artists := extractArtists(artistsData)
			artistNames := []string{}
			for _, a := range artists {
				artistNames = append(artistNames, getString(a, "name"))
			}
			artistsStr := strings.Join(artistNames, ", ")

			// Album
			albumData := getMap(track, "albumOfTrack")
			album := getString(albumData, "name")

			// Duration
			durMs := getFloat64(getMap(track, "duration"), "totalMilliseconds")
			totalSeconds := int(durMs) / 1000
			minutes := totalSeconds / 60
			seconds := totalSeconds % 60
			durationStr := fmt.Sprintf("%d:%02d", minutes, seconds)

			// Cover
			cover := extractCoverImage(getMap(albumData, "coverArt"))
			coverURL := ""
			if cStr, ok := cover.(string); ok {
				coverURL = cStr
			}

			results = append(results, SearchResult{
				ID:       id,
				Name:     name,
				Artists:  artistsStr,
				Album:    album,
				Duration: durationStr,
				CoverURL: coverURL,
			})
		}
	}

	return results, nil
}

// GetPreviewURL scrapes the Spotify embed page for a preview MP3
func (c *SpotifyClient) GetPreviewURL(trackID string) (string, error) {
	embedURL := fmt.Sprintf("https://open.spotify.com/embed/track/%s", trackID)

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(embedURL)
	if err != nil {
		return "", fmt.Errorf("failed to fetch embed page: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response body: %w", err)
	}

	html := string(body)
	re := regexp.MustCompile(`https://p\.scdn\.co/mp3-preview/[a-zA-Z0-9]+`)
	match := re.FindString(html)

	if match == "" {
		return "", errors.New("preview URL not found")
	}

	return match, nil
}
