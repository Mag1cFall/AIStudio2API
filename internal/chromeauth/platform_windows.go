//go:build windows

package chromeauth

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode"

	_ "github.com/mattn/go-sqlite3"
)

// DefaultChromeRoot 返回稳定版 Chrome User Data 目录
func DefaultChromeRoot() (string, error) {
	localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
	if localAppData == "" {
		return "", fmt.Errorf("环境变量 LOCALAPPDATA 为空")
	}
	return filepath.Join(localAppData, "Google", "Chrome", "User Data"), nil
}

func ensurePlatformImport() error {
	return nil
}

const discoverConcurrency = 8

// Discover 只读列出本机 Chrome Google 账号，本机没有 Chrome 用户数据时为空
// 按自然序排列 Profile，并发读取各 Profile 的 Preferences 与 Web Data 副本
func Discover(chromeRoot string) ([]Account, error) {
	data, err := os.ReadFile(filepath.Join(chromeRoot, "Local State"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 Chrome Local State: %w", err)
	}
	var state struct {
		Profile struct {
			InfoCache map[string]struct {
				Name     string `json:"name"`
				UserName string `json:"user_name"`
			} `json:"info_cache"`
		} `json:"profile"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("解析 Chrome Local State: %w", err)
	}
	if state.Profile.InfoCache == nil {
		return nil, fmt.Errorf("Chrome Local State 缺少 profile.info_cache")
	}

	profiles := make([]string, 0, len(state.Profile.InfoCache))
	for profile := range state.Profile.InfoCache {
		profiles = append(profiles, profile)
	}
	sort.Slice(profiles, func(i int, j int) bool {
		return naturalLess(profiles[i], profiles[j])
	})
	perProfile := make([][]Account, len(profiles))
	workers := min(discoverConcurrency, len(profiles))
	jobs := make(chan int, len(profiles))
	for index := range profiles {
		jobs <- index
	}
	close(jobs)
	var group sync.WaitGroup
	for range workers {
		group.Go(func() {
			for index := range jobs {
				profile := profiles[index]
				info := state.Profile.InfoCache[profile]
				identities, acceptLanguage, err := profilePreferences(chromeRoot, profile)
				if err != nil {
					perProfile[index] = []Account{{
						ID: profile, Profile: profile, DisplayName: info.Name, Email: info.UserName,
					}}
					continue
				}
				records, recordsErr := readTokenServices(chromeRoot, profile)
				seen := map[string]bool{}
				var items []Account
				for _, identity := range identities {
					if identity.Gaia == "" || seen[identity.Gaia] {
						continue
					}
					seen[identity.Gaia] = true
					record, found := records[identity.Gaia]
					items = append(items, Account{
						ID: profile + "/" + identity.Gaia, GaiaID: identity.Gaia,
						Profile: profile, DisplayName: info.Name, Email: identity.Email,
						Importable:     recordsErr == nil && found && strings.HasPrefix(string(record.encryptedToken), "v20"),
						token:          record,
						hasToken:       recordsErr == nil && found,
						acceptLanguage: acceptLanguage,
					})
				}
				perProfile[index] = items
			}
		})
	}
	group.Wait()
	accounts := make([]Account, 0, len(profiles))
	for _, items := range perProfile {
		accounts = append(accounts, items...)
	}
	return accounts, nil
}

type profileIdentity struct {
	Gaia  string `json:"gaia"`
	Email string `json:"email"`
}

func profilePreferences(chromeRoot string, profile string) ([]profileIdentity, string, error) {
	data, err := os.ReadFile(filepath.Join(chromeRoot, profile, "Preferences"))
	if err != nil {
		return nil, "", fmt.Errorf("读取 %s Preferences: %w", profile, err)
	}
	var preferences struct {
		Accounts []profileIdentity `json:"account_info"`
		Intl     struct {
			AcceptLanguages   string `json:"accept_languages"`
			SelectedLanguages string `json:"selected_languages"`
		} `json:"intl"`
	}
	if err := json.Unmarshal(data, &preferences); err != nil {
		return nil, "", fmt.Errorf("解析 %s Preferences: %w", profile, err)
	}
	languages := preferences.Intl.AcceptLanguages
	if strings.TrimSpace(languages) == "" {
		languages = preferences.Intl.SelectedLanguages
	}
	return preferences.Accounts, acceptLanguageHeader(languages), nil
}

func copyFile(src string, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

// openWebData 将 Profile 的 Web Data 与 -wal 复制到临时目录后只读打开，避免与运行中的 Chrome 争锁
// 调用方必须执行返回的 closeDatabase 以关闭句柄并删除临时目录
func openWebData(chromeRoot string, profile string) (database *sql.DB, closeDatabase func(), err error) {
	tempDir, err := os.MkdirTemp("", "aistudio2api-webdata-*")
	if err != nil {
		return nil, nil, fmt.Errorf("创建 Web Data 临时目录: %w", err)
	}
	defer func() {
		if err != nil {
			os.RemoveAll(tempDir)
		}
	}()
	databasePath := filepath.Join(chromeRoot, profile, "Web Data")
	copyPath := filepath.Join(tempDir, "Web Data")
	if err = copyFile(databasePath, copyPath); err != nil {
		return nil, nil, fmt.Errorf("复制 %s Web Data: %w", profile, err)
	}
	if err = copyFile(databasePath+"-wal", copyPath+"-wal"); err != nil && !os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("复制 %s Web Data-wal: %w", profile, err)
	}
	uri := url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(copyPath), RawQuery: "mode=ro"}
	if database, err = sql.Open("sqlite3", uri.String()); err != nil {
		return nil, nil, fmt.Errorf("打开 %s Web Data: %w", profile, err)
	}
	database.SetMaxOpenConns(1)
	return database, func() {
		database.Close()
		os.RemoveAll(tempDir)
	}, nil
}

// readTokenServices 读取 Profile 中全部 Google 账号的 token_service 记录，键为 Gaia ID
func readTokenServices(chromeRoot string, profile string) (map[string]tokenRecord, error) {
	database, closeDatabase, err := openWebData(chromeRoot, profile)
	if err != nil {
		return nil, err
	}
	defer closeDatabase()
	rows, err := database.Query("SELECT service, encrypted_token, binding_key FROM token_service WHERE service LIKE 'AccountId-%'")
	if err != nil {
		return nil, fmt.Errorf("读取 %s token_service: %w", profile, err)
	}
	defer rows.Close()
	records := map[string]tokenRecord{}
	for rows.Next() {
		var service string
		var record tokenRecord
		if err := rows.Scan(&service, &record.encryptedToken, &record.bindingKey); err != nil {
			return nil, fmt.Errorf("解析 %s token_service: %w", profile, err)
		}
		records[strings.TrimPrefix(service, "AccountId-")] = record
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读取 %s token_service: %w", profile, err)
	}
	return records, nil
}

// readTokenService 返回一个账号的 Gaia ID、加密 refresh token 与 wrapped binding key
func readTokenService(chromeRoot string, profile string, gaiaID string) (string, []byte, []byte, error) {
	records, err := readTokenServices(chromeRoot, profile)
	if err != nil {
		return "", nil, nil, err
	}
	record, found := records[gaiaID]
	if !found {
		return "", nil, nil, fmt.Errorf("%s 的 token_service 没有 %s 的记录", profile, gaiaID)
	}
	if len(record.encryptedToken) == 0 {
		return "", nil, nil, fmt.Errorf("%s 的 token_service 缺少认证材料", profile)
	}
	return gaiaID, record.encryptedToken, record.bindingKey, nil
}

func naturalLess(left string, right string) bool {
	leftParts := splitNatural(left)
	rightParts := splitNatural(right)
	for index := 0; index < len(leftParts) && index < len(rightParts); index++ {
		leftNumber, leftErr := strconv.Atoi(leftParts[index])
		rightNumber, rightErr := strconv.Atoi(rightParts[index])
		if leftErr == nil && rightErr == nil {
			if leftNumber != rightNumber {
				return leftNumber < rightNumber
			}
			continue
		}
		comparison := strings.Compare(strings.ToLower(leftParts[index]), strings.ToLower(rightParts[index]))
		if comparison != 0 {
			return comparison < 0
		}
	}
	return len(leftParts) < len(rightParts)
}

func splitNatural(value string) []string {
	if value == "" {
		return nil
	}
	parts := make([]string, 0)
	start := 0
	lastDigit := unicode.IsDigit(rune(value[0]))
	for index, character := range value {
		isDigit := unicode.IsDigit(character)
		if index != 0 && isDigit != lastDigit {
			parts = append(parts, value[start:index])
			start = index
		}
		lastDigit = isDigit
	}
	return append(parts, value[start:])
}

func isConnResetError(err error) bool {
	return errors.Is(err, syscall.WSAECONNRESET) || errors.Is(err, syscall.WSAECONNABORTED) || errors.Is(err, syscall.ECONNRESET)
}
