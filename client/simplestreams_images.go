package incus

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/simplestreams"
	"github.com/lxc/incus/v7/shared/subprocess"
	"github.com/lxc/incus/v7/shared/util"
)

// Image handling functions

// GetImages returns a list of available images as Image structs.
func (r *ProtocolSimpleStreams) GetImages() ([]api.Image, error) {
	return r.ssClient.ListImages()
}

// GetImagesAllProjects returns a list of available images as Image structs.
func (r *ProtocolSimpleStreams) GetImagesAllProjects() ([]api.Image, error) {
	return r.GetImages()
}

// GetImagesAllProjectsWithFilter returns a filtered list of available images as Image structs.
func (r *ProtocolSimpleStreams) GetImagesAllProjectsWithFilter(filters []string) ([]api.Image, error) {
	return nil, errors.New("GetImagesWithFilter is not supported by the simplestreams protocol")
}

// GetImageFingerprints returns a list of available image fingerprints.
func (r *ProtocolSimpleStreams) GetImageFingerprints() ([]string, error) {
	// Get all the images from simplestreams
	images, err := r.ssClient.ListImages()
	if err != nil {
		return nil, err
	}

	// And now extract just the fingerprints
	fingerprints := []string{}
	for _, img := range images {
		fingerprints = append(fingerprints, img.Fingerprint)
	}

	return fingerprints, nil
}

// GetImagesWithFilter returns a filtered list of available images as Image structs.
func (r *ProtocolSimpleStreams) GetImagesWithFilter(_ []string) ([]api.Image, error) {
	return nil, errors.New("GetImagesWithFilter is not supported by the simplestreams protocol")
}

// GetImage returns an Image struct for the provided fingerprint.
func (r *ProtocolSimpleStreams) GetImage(fingerprint string) (*api.Image, string, error) {
	image, err := r.ssClient.GetImage(fingerprint)
	if err != nil {
		return nil, "", fmt.Errorf("Failed getting image: %w", err)
	}

	return image, "", err
}

// limitedWriteSeeker fails writes going past limit bytes from the last seek.
type limitedWriteSeeker struct {
	io.WriteSeeker

	limit   int64
	written int64
}

// Seek resets the write count.
func (w *limitedWriteSeeker) Seek(offset int64, whence int) (int64, error) {
	w.written = 0

	return w.WriteSeeker.Seek(offset, whence)
}

// Write writes to the underlying writer until the limit is reached.
func (w *limitedWriteSeeker) Write(p []byte) (int, error) {
	if w.written+int64(len(p)) > w.limit {
		return 0, errors.New("File is larger than the size in the image index")
	}

	n, err := w.WriteSeeker.Write(p)
	w.written += int64(n)

	return n, err
}

// GetImageFile downloads an image from the server, returning an ImageFileResponse struct.
func (r *ProtocolSimpleStreams) GetImageFile(fingerprint string, req ImageFileRequest) (*ImageFileResponse, error) {
	// Quick checks.
	if req.MetaFile == nil && req.RootfsFile == nil {
		return nil, errors.New("No file requested")
	}

	// Attempt to download from host
	if util.PathExists("/dev/incus/sock") && os.Geteuid() == 0 {
		unixURI := fmt.Sprintf("http://unix.socket/1.0/images/%s/export", url.PathEscape(fingerprint))

		// Setup the HTTP client
		devIncusHTTP, err := unixHTTPClient(nil, "/dev/incus/sock")
		if err == nil {
			resp, err := incusDownloadImage(fingerprint, unixURI, r.httpUserAgent, devIncusHTTP.Do, req)
			if err == nil {
				return resp, nil
			}

			if errors.Is(err, context.Canceled) {
				return nil, err
			}
		}
	}

	// Use relatively short response header timeout so as not to hold the image lock open too long.
	// Deference client and transport in order to clone them so as to not modify timeout of base client.
	httpClient := *r.http
	httpTransport := httpClient.Transport.(*http.Transport).Clone()
	httpTransport.ResponseHeaderTimeout = 30 * time.Second
	httpClient.Transport = httpTransport

	// Get the image and expand the fingerprint.
	image, err := r.ssClient.GetImage(fingerprint)
	if err != nil {
		return nil, err
	}

	fingerprint = image.Fingerprint

	// Get the file list
	files, err := r.ssClient.GetFiles(fingerprint)
	if err != nil {
		return nil, err
	}

	// Prepare the response
	resp := ImageFileResponse{}

	// Download function
	download := func(file simplestreams.DownloadableFile, filename string, target io.WriteSeeker) (int64, error) {
		writer := target
		if file.Size > 0 {
			writer = &limitedWriteSeeker{WriteSeeker: target, limit: file.Size}
		}

		// Try over http (only when the size is known as the hash is only checked at the end)
		if file.Size > 0 {
			uri, err := urlJoinPathAbsolute(fmt.Sprintf("http://%s", strings.TrimPrefix(r.httpHost, "https://")), file.Path)
			if err != nil {
				return -1, err
			}

			size, err := util.DownloadFileHash(context.TODO(), &httpClient, r.httpUserAgent, req.ProgressHandler, req.Canceler, filename, uri, file.Sha256, sha256.New(), writer)
			if err == nil {
				return size, nil
			}

			// Handle cancellation
			if errors.Is(err, context.Canceled) {
				return -1, err
			}
		}

		// Try over https
		uri, err := urlJoinPathAbsolute(r.httpHost, file.Path)
		if err != nil {
			return -1, err
		}

		size, err := util.DownloadFileHash(context.TODO(), &httpClient, r.httpUserAgent, req.ProgressHandler, req.Canceler, filename, uri, file.Sha256, sha256.New(), writer)
		if err != nil {
			if errors.Is(err, util.ErrNotFound) {
				logger.Info("Unable to download file by hash, invalidate potentially outdated cache", logger.Ctx{"filename": filename, "uri": uri, "hash": file.Sha256})
				r.ssClient.InvalidateCache()
			}

			return -1, err
		}

		return size, nil
	}

	// Download the Incus image file
	meta, ok := files["meta"]
	if ok && req.MetaFile != nil {
		size, err := download(meta, "metadata", req.MetaFile)
		if err != nil {
			return nil, err
		}

		// Basename the server-provided name to prevent path traversal.
		resp.MetaName = filepath.Base(meta.Path)
		resp.MetaSize = size
	}

	// Download the rootfs
	rootfs, ok := files["root"]
	if ok && req.RootfsFile != nil {
		// Look for deltas (requires xdelta3)
		downloaded := false
		_, err := exec.LookPath("xdelta3")
		if err == nil && req.DeltaSourceRetriever != nil {
			applyDelta := func(file simplestreams.DownloadableFile, srcPath string, target io.Writer) (int64, error) {
				// Create temporary file for the delta
				deltaFile, err := os.CreateTemp(r.tempPath, "incus_image_")
				if err != nil {
					return -1, err
				}

				defer logger.WarnOnError(deltaFile.Close, "Failed to close temporary file")

				defer logger.WarnOnError(func() error { return os.Remove(deltaFile.Name()) }, "Failed to remove temporary file")

				// Download the delta
				_, err = download(file, "rootfs delta", deltaFile)
				if err != nil {
					return -1, err
				}

				// Create temporary file for the delta
				patchedFile, err := os.CreateTemp(r.tempPath, "incus_image_")
				if err != nil {
					return -1, err
				}

				defer logger.WarnOnError(patchedFile.Close, "Failed to close temporary file")

				defer logger.WarnOnError(func() error { return os.Remove(patchedFile.Name()) }, "Failed to remove temporary file")

				// Apply it
				_, err = subprocess.RunCommand("xdelta3", "-f", "-d", "-s", srcPath, deltaFile.Name(), patchedFile.Name())
				if err != nil {
					return -1, err
				}

				// Copy to the target
				size, err := util.SafeCopy(req.RootfsFile, patchedFile)
				if err != nil {
					return -1, err
				}

				return size, nil
			}

			for filename, file := range files {
				_, srcFingerprint, prefixFound := strings.Cut(filename, "root.delta-")
				if !prefixFound {
					continue
				}

				// The delta base comes from the server and is used to locate a local file.
				if len(srcFingerprint) != 64 || strings.TrimLeft(srcFingerprint, "0123456789abcdef") != "" {
					continue
				}

				// Check if we have the source file for the delta
				srcPath := req.DeltaSourceRetriever(srcFingerprint, "rootfs")
				if srcPath == "" {
					continue
				}

				size, err := applyDelta(file, srcPath, req.RootfsFile)
				if err != nil {
					return nil, err
				}

				// Basename the server-provided name to prevent path traversal.
				resp.RootfsName = filepath.Base(rootfs.Path)
				resp.RootfsSize = size
				downloaded = true
			}
		}

		// Download the whole file
		if !downloaded {
			size, err := download(rootfs, "rootfs", req.RootfsFile)
			if err != nil {
				return nil, err
			}

			// Basename the server-provided name to prevent path traversal.
			resp.RootfsName = filepath.Base(rootfs.Path)
			resp.RootfsSize = size
		}
	}

	// Validate the full image hash.
	//
	// Normally we'd do that as we download the image to avoid having to
	// re-read the data, but because the simplestreams allows retries (HTTP to HTTPS),
	// we don't have a clean reader that can be used for that.
	//
	// Another situation where we couldn't do a streaming hash anyway is when processing delta images.
	hash256 := sha256.New()

	if resp.MetaSize > 0 && req.MetaFile != nil {
		_, err = req.MetaFile.Seek(0, io.SeekStart)
		if err != nil {
			return nil, err
		}

		// Only hash what gets returned, a failed attempt may have left more behind.
		_, err := util.SafeCopy(hash256, io.LimitReader(req.MetaFile, resp.MetaSize))
		if err != nil {
			return nil, err
		}
	}

	if resp.RootfsSize > 0 && req.RootfsFile != nil {
		_, err = req.RootfsFile.Seek(0, io.SeekStart)
		if err != nil {
			return nil, err
		}

		_, err := util.SafeCopy(hash256, io.LimitReader(req.RootfsFile, resp.RootfsSize))
		if err != nil {
			return nil, err
		}
	}

	hash := fmt.Sprintf("%x", hash256.Sum(nil))
	if hash != fingerprint {
		return nil, fmt.Errorf("Image fingerprint doesn't match. Got %s expected %s", hash, fingerprint)
	}

	return &resp, nil
}

// GetImageSecret isn't relevant for the simplestreams protocol.
func (r *ProtocolSimpleStreams) GetImageSecret(_ string) (string, error) {
	return "", errors.New("Private images aren't supported by the simplestreams protocol")
}

// GetPrivateImage isn't relevant for the simplestreams protocol.
func (r *ProtocolSimpleStreams) GetPrivateImage(_ string, _ string) (*api.Image, string, error) {
	return nil, "", errors.New("Private images aren't supported by the simplestreams protocol")
}

// GetPrivateImageFile isn't relevant for the simplestreams protocol.
func (r *ProtocolSimpleStreams) GetPrivateImageFile(_ string, _ string, _ ImageFileRequest) (*ImageFileResponse, error) {
	return nil, errors.New("Private images aren't supported by the simplestreams protocol")
}

// GetImageAliases returns the list of available aliases as ImageAliasesEntry structs.
func (r *ProtocolSimpleStreams) GetImageAliases() ([]api.ImageAliasesEntry, error) {
	return r.ssClient.ListAliases()
}

// GetImageAliasNames returns the list of available alias names.
func (r *ProtocolSimpleStreams) GetImageAliasNames() ([]string, error) {
	// Get all the images from simplestreams
	aliases, err := r.ssClient.ListAliases()
	if err != nil {
		return nil, err
	}

	// And now extract just the names
	names := []string{}
	for _, alias := range aliases {
		names = append(names, alias.Name)
	}

	return names, nil
}

// GetImageAlias returns an existing alias as an ImageAliasesEntry struct.
func (r *ProtocolSimpleStreams) GetImageAlias(name string) (*api.ImageAliasesEntry, string, error) {
	alias, err := r.ssClient.GetAlias("container", name)
	if err != nil {
		alias, err = r.ssClient.GetAlias("virtual-machine", name)
		if err != nil {
			return nil, "", err
		}
	}

	return alias, "", err
}

// GetImageAliasType returns an existing alias as an ImageAliasesEntry struct.
func (r *ProtocolSimpleStreams) GetImageAliasType(imageType string, name string) (*api.ImageAliasesEntry, string, error) {
	if imageType == "" {
		return r.GetImageAlias(name)
	}

	alias, err := r.ssClient.GetAlias(imageType, name)
	if err != nil {
		return nil, "", err
	}

	return alias, "", err
}

// GetImageAliasArchitectures returns a map of architectures / targets.
func (r *ProtocolSimpleStreams) GetImageAliasArchitectures(imageType string, name string) (map[string]*api.ImageAliasesEntry, error) {
	if imageType == "" {
		aliases, err := r.ssClient.GetAliasArchitectures("container", name)
		if err != nil {
			aliases, err = r.ssClient.GetAliasArchitectures("virtual-machine", name)
			if err != nil {
				return nil, err
			}
		}

		return aliases, nil
	}

	return r.ssClient.GetAliasArchitectures(imageType, name)
}

// ExportImage exports (copies) an image to a remote server.
func (r *ProtocolSimpleStreams) ExportImage(_ string, _ api.ImageExportPost) (Operation, error) {
	return nil, errors.New("Exporting images is not supported by the simplestreams protocol")
}

func urlJoinPathAbsolute(baseHost string, path string) (result string, err error) {
	if strings.HasPrefix("/", path) {
		// absolute path
		baseHostURL, err := url.ParseRequestURI(baseHost)
		if err != nil {
			return "", err
		}

		baseHostURL.Path = path

		return baseHostURL.String(), nil
	}

	// relative path
	return url.JoinPath(baseHost, path)
}
