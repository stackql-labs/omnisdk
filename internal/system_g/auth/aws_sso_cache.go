package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

type ssoCache struct{ dir, key string }

type ssoCacheRecord struct {
	Registration ssoRegistration
	Token        ssoToken
	ExpiresAt    time.Time
}

var errSSOCache = errors.New("AWS Identity Center cache is unavailable or has unsafe permissions")

func newSSOSession(profile AWSSSOProfile, endpoints AWSSSOEndpoints, cacheDir string) *AWSSSOSession {
	s := &AWSSSOSession{
		profile: profile, endpoints: endpoints, now: time.Now,
		lock: make(chan struct{}, 1), roles: make(map[[2]string]facade.AWSCredentials),
	}
	if cacheDir != "" {
		identity, _ := json.Marshal([]any{profile.Session, profile.Region, profile.StartURL, profile.scopes(), endpoints})
		hash := sha256.Sum256(identity)
		s.cache = &ssoCache{cacheDir, hex.EncodeToString(hash[:])}
	}
	return s
}

func CachedAWSSSOSource(profile AWSSSOProfile, overrides AWSSSOEndpoints, cacheDir string) (facade.AWSCredentialSource, error) {
	endpoints, err := resolveSSOEndpoints(profile.Region, overrides)
	if err != nil {
		return nil, err
	}
	s := newSSOSession(profile, endpoints, cacheDir)
	return ssoRoleSource{s, profile.Account, profile.Role}, nil
}

func RevokeCachedAWSSSO(ctx context.Context, profile AWSSSOProfile, overrides AWSSSOEndpoints, cacheDir string) error {
	endpoints, err := resolveSSOEndpoints(profile.Region, overrides)
	if err != nil {
		return err
	}
	s := newSSOSession(profile, endpoints, cacheDir)
	if s.cache == nil {
		return nil
	}
	err = s.cache.locked(ctx, false, s.cache.remove)
	if errors.Is(err, ErrAWSSignInRequired) {
		return nil
	}
	return err
}

func (c ssoCache) locked(ctx context.Context, create bool, use func(*os.Root) error) error {
	if runtime.GOOS != "windows" {
		parent, err := os.Stat(filepath.Dir(c.dir))
		if !create && errors.Is(err, fs.ErrNotExist) {
			return ErrAWSSignInRequired
		}
		if err != nil || !parent.IsDir() || parent.Mode().Perm()&0022 != 0 {
			return errSSOCache
		}
	}
	if create {
		if err := makeSSOCacheDir(c.dir); err != nil && !errors.Is(err, fs.ErrExist) {
			return errSSOCache
		}
	}
	info, err := os.Lstat(c.dir)
	if !create && errors.Is(err, fs.ErrNotExist) {
		return ErrAWSSignInRequired
	}
	if err != nil || !info.IsDir() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return errSSOCache
	}
	root, err := os.OpenRoot(c.dir)
	if err != nil {
		return errSSOCache
	}
	defer root.Close()
	if err := privateCacheFile(root, c.key+".lock"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	lock, err := root.OpenFile(c.key+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return errSSOCache
	}
	defer lock.Close()
	if err := lockSSOFile(ctx, lock); err != nil {
		return err
	}
	return use(root)
}

func privateCacheFile(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return fs.ErrNotExist
	}
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return errSSOCache
	}
	return nil
}

func (c ssoCache) read(root *os.Root) (ssoCacheRecord, error) {
	var record ssoCacheRecord
	name := c.key + ".json"
	if err := privateCacheFile(root, name); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return record, ErrAWSSignInRequired
		}
		return record, err
	}
	f, err := root.Open(name)
	if err != nil {
		return record, errSSOCache
	}
	defer f.Close()
	if json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&record) != nil ||
		record.Token.AccessToken == "" || record.ExpiresAt.IsZero() {
		return ssoCacheRecord{}, ErrAWSSignInRequired
	}
	return record, nil
}

func (c ssoCache) write(root *os.Root, record ssoCacheRecord) error {
	// The app root can live inside a repository. Ignore newly cached credentials.
	ignore, err := root.OpenFile(".gitignore", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		_, err = ignore.WriteString("*\n")
		closeErr := ignore.Close()
		if err != nil || closeErr != nil {
			_ = root.Remove(".gitignore")
			return errSSOCache
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return errSSOCache
	}
	name := c.key + "." + rand.Text() + ".tmp"
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errSSOCache
	}
	defer root.Remove(name)
	encodeErr := json.NewEncoder(f).Encode(record)
	syncErr := f.Sync()
	closeErr := f.Close()
	if encodeErr != nil || syncErr != nil || closeErr != nil || root.Rename(name, c.key+".json") != nil {
		return errSSOCache
	}
	return nil
}

func (c ssoCache) remove(root *os.Root) error {
	if err := root.Remove(c.key + ".json"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errSSOCache
	}
	return nil
}

func (s *AWSSSOSession) cacheRecord() ssoCacheRecord {
	return ssoCacheRecord{s.registration, s.token, s.tokenExpiry}
}

func (s *AWSSSOSession) loadCachedToken(ctx context.Context, role [2]string) error {
	return s.cache.locked(ctx, false, func(root *os.Root) error {
		record, err := s.cache.read(root)
		if err != nil {
			return err
		}
		if record.Registration != s.registration {
			clear(s.roles)
		}
		s.registration, s.token, s.tokenExpiry = record.Registration, record.Token, record.ExpiresAt
		if s.now().Before(s.tokenExpiry) || s.now().Add(time.Minute).Before(s.roles[role].Expiration) {
			return nil
		}
		if err := s.refreshToken(ctx); err != nil {
			if errors.Is(err, ErrAWSSignInRequired) {
				if removeErr := s.cache.remove(root); removeErr != nil {
					return removeErr
				}
			}
			return err
		}
		return s.cache.write(root, s.cacheRecord())
	})
}
