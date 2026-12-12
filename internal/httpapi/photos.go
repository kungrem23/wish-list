package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	_ "golang.org/x/image/webp"

	"wishlist/internal/photos"
	"wishlist/internal/platform"
	"wishlist/internal/problem"
	"wishlist/internal/wishlists"
)

const maxPhotoBytes = 5 << 20

var (
	errPhotoSize        = problem.New(http.StatusRequestEntityTooLarge, "Максимальный размер одной фотографии — 5 МБ")
	errPhotoFormat      = problem.New(http.StatusBadRequest, "Выберите фотографию в формате JPEG, PNG или WebP")
	errPhotoNotFound    = problem.New(http.StatusNotFound, "Фотография не найдена")
	errPhotoUnavailable = problem.New(http.StatusServiceUnavailable, "Хранилище фотографий недоступно")
)

type photoReference struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

func photoReferences(giftPath string, ids []string) []photoReference {
	var result []photoReference
	for _, id := range ids {
		result = append(result, photoReference{id, giftPath + "/photos/" + id})
	}
	return result
}

func activityPhotoReferences(giftID int64, ids []string) []photoReference {
	return photoReferences("/api/v1/activity/gifts/"+strconv.FormatInt(giftID, 10), ids)
}

func validPhotoID(id string) bool {
	id = strings.TrimPrefix(id, photos.PreviewPrefix)
	data, err := base64.RawURLEncoding.Strict().DecodeString(id)
	return err == nil && len(id) == 43 && len(data) == 32
}

func (a *api) beginPhotoUpload(w http.ResponseWriter, r *http.Request, userID int64) (func(), error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	if wait := a.uploadLimits.take(strconv.FormatInt(userID, 10), time.Now()); wait > 0 {
		setRetryAfter(w, wait)
		return nil, problem.New(http.StatusTooManyRequests, "Слишком много загрузок. Повторите позже")
	}
	select {
	case a.uploadSlots <- struct{}{}:
		return func() { <-a.uploadSlots }, nil
	default:
		a.metrics.slotRejections.Inc()
		setRetryAfter(w, time.Second)
		return nil, problem.New(http.StatusServiceUnavailable, "Загрузка фотографий временно занята")
	}
}

func (a *api) saveGiftWithPhotos(w http.ResponseWriter, r *http.Request, userID, listID, giftID int64) error {
	release, err := a.beginPhotoUpload(w, r, userID)
	if err != nil {
		return err
	}
	defer release()
	r.Body = http.MaxBytesReader(w, r.Body, wishlists.MaxGiftPhotos*maxPhotoBytes+2*maxJSONBytes)
	if err := r.ParseMultipartForm(512 << 10); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || errors.Is(err, multipart.ErrMessageTooLarge) {
			return problem.New(http.StatusRequestEntityTooLarge, "Запрос с фотографиями слишком большой")
		}
		return problem.New(http.StatusBadRequest, "Некорректная форма подарка")
	}
	defer r.MultipartForm.RemoveAll()

	cardFields := r.MultipartForm.Value["card"]
	if len(cardFields) != 1 || len(cardFields[0]) > maxJSONBytes {
		return problem.New(http.StatusBadRequest, "Передайте одну карточку подарка")
	}
	card, err := decodeJSON[wishlists.Card](strings.NewReader(cardFields[0]))
	if err != nil {
		return err
	}
	files := r.MultipartForm.File["photo"]
	removed := r.MultipartForm.Value["remove_photo"]
	if len(files) > wishlists.MaxGiftPhotos || len(removed) > wishlists.MaxGiftPhotos {
		return problem.New(http.StatusBadRequest, "На карточке может быть не больше 5 фотографий")
	}
	changes := wishlists.PhotoChanges{Remove: removed}
	for _, id := range removed {
		if !validPhotoID(id) {
			return problem.New(http.StatusBadRequest, "Некорректный идентификатор фотографии")
		}
	}
	if len(files) > 0 {
		if a.photos == nil {
			return errPhotoUnavailable
		}
		prepared := make([]preparedPhoto, 0, len(files))
		for _, file := range files {
			photo, err := preparePhoto(r.Context(), file, 640)
			if err != nil {
				return err
			}
			prepared = append(prepared, photo)
			changes.Add = append(changes.Add, photo.ID)
		}
		changes.Upload = func(ctx context.Context, tx pgx.Tx) error {
			objects := make([]photos.UploadObject, len(files))
			for i, photo := range prepared {
				objects[i] = photo.UploadObject
			}
			if err := photos.TrackUploads(ctx, a.wishlists.DB, userID, objects); err != nil {
				return err
			}
			if err := photos.LockUploads(ctx, tx, changes.Add); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			for _, photo := range prepared {
				if err := a.uploadPhoto(ctx, photo); err != nil {
					slog.Error("upload gift photo", "error", err)
					return errPhotoUnavailable
				}
			}
			return nil
		}
	}
	return a.wishlists.SaveGiftWithPhotos(r.Context(), userID, listID, giftID, card, changes)
}

type preparedPhoto struct {
	photos.UploadObject
	header      *multipart.FileHeader
	contentType string
	preview     []byte
}

func preparePhoto(ctx context.Context, header *multipart.FileHeader, edge int) (preparedPhoto, error) {
	var p preparedPhoto
	if header.Size > maxPhotoBytes {
		return p, errPhotoSize
	}
	file, err := header.Open()
	if err != nil {
		return p, err
	}
	defer file.Close()
	config, format, err := image.DecodeConfig(file)
	if err != nil || (format != "jpeg" && format != "png" && format != "webp") {
		return p, errPhotoFormat
	}
	if config.Width < 1 || config.Height < 1 || config.Width > 8192 || config.Height > 8192 {
		return p, problem.New(http.StatusBadRequest, "Сторона фотографии не должна превышать 8192 пикселя")
	}
	preview, err := photos.MakePreview(ctx, file, config, header.Size, edge)
	if err != nil {
		if ctx.Err() != nil {
			return p, ctx.Err()
		}
		return p, errPhotoFormat
	}
	id := platform.Token()
	if len(preview) > 0 {
		id = photos.PreviewPrefix + id
	}
	return preparedPhoto{
		UploadObject: photos.UploadObject{ID: id, Size: header.Size, PreviewBytes: int64(len(preview))},
		header:       header, contentType: "image/" + format, preview: preview,
	}, nil
}

func (a api) uploadPhoto(ctx context.Context, p preparedPhoto) error {
	file, err := p.header.Open()
	if err != nil {
		return err
	}
	defer file.Close()
	err = a.photos.Put(ctx, p.ID, p.contentType, p.Size, file)
	if err == nil && len(p.preview) > 0 {
		err = a.photos.Put(ctx, photos.PreviewKey(p.ID), "image/jpeg", p.PreviewBytes, bytes.NewReader(p.preview))
	}
	if err != nil {
		a.metrics.photoWriteErrors.Inc()
	}
	return err
}

func (a api) giftPhoto(w http.ResponseWriter, r *http.Request, userID int64) error {
	giftID, err := pathID(r, "gift")
	if err != nil {
		return err
	}
	photoID := r.PathValue("photo")
	if !validPhotoID(photoID) {
		return errPhotoNotFound
	}
	if token := r.PathValue("token"); token != "" {
		err = a.wishlists.SharedGiftPhoto(r.Context(), userID, giftID, photoID, token)
	} else {
		listID, pathErr := pathID(r, "id")
		if pathErr != nil {
			return pathErr
		}
		err = a.wishlists.OwnGiftPhoto(r.Context(), userID, listID, giftID, photoID)
	}
	if err != nil {
		return err
	}
	return a.streamPhoto(w, r, photoID)
}

func (a api) activityGiftPhoto(w http.ResponseWriter, r *http.Request, userID int64) error {
	giftID, err := pathID(r, "gift")
	if err != nil {
		return err
	}
	photoID := r.PathValue("photo")
	if !validPhotoID(photoID) {
		return errPhotoNotFound
	}
	if err := a.wishlists.ActivityGiftPhoto(r.Context(), userID, giftID, photoID); err != nil {
		return err
	}
	return a.streamPhoto(w, r, photoID)
}

func (a api) streamPhoto(w http.ResponseWriter, r *http.Request, photoID string) error {
	if a.photos == nil {
		return errPhotoUnavailable
	}
	if r.URL.Query().Get("variant") == "preview" && photos.HasPreview(photoID) {
		photoID = photos.PreviewKey(photoID)
	}
	object, err := a.photos.Get(r.Context(), photoID)
	if errors.Is(err, photos.ErrNotFound) {
		return errPhotoNotFound
	}
	if err != nil {
		slog.Error("read gift photo", "error", err)
		return errPhotoUnavailable
	}
	defer object.Body.Close()
	switch object.ContentType {
	case "image/jpeg", "image/png", "image/webp":
		w.Header().Set("Content-Type", object.ContentType)
	default:
		return errPhotoNotFound
	}
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	if object.Size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(object.Size, 10))
	}
	if r.Method != http.MethodHead {
		if _, err := io.Copy(w, object.Body); err != nil {
			slog.Error("stream gift photo", "error", err)
		}
	}
	return nil
}

func (a *api) uploadAvatar(w http.ResponseWriter, r *http.Request, userID int64, attach func(string, photos.Upload) error) error {
	if a.photos == nil {
		return errPhotoUnavailable
	}
	release, err := a.beginPhotoUpload(w, r, userID)
	if err != nil {
		return err
	}
	defer release()
	r.Body = http.MaxBytesReader(w, r.Body, maxPhotoBytes+maxJSONBytes)
	if err := r.ParseMultipartForm(512 << 10); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || errors.Is(err, multipart.ErrMessageTooLarge) {
			return errPhotoSize
		}
		return problem.New(http.StatusBadRequest, "Некорректная форма аватарки")
	}
	defer r.MultipartForm.RemoveAll()
	files := r.MultipartForm.File["photo"]
	if len(files) != 1 {
		return problem.New(http.StatusBadRequest, "Выберите одну аватарку")
	}
	file := files[0]
	photo, err := preparePhoto(r.Context(), file, 320)
	if err != nil {
		return err
	}
	id := photo.ID
	return attach(id, func(ctx context.Context, tx pgx.Tx) error {
		if err := photos.TrackUploads(ctx, a.wishlists.DB, userID, []photos.UploadObject{photo.UploadObject}); err != nil {
			return err
		}
		if err := photos.LockUploads(ctx, tx, []string{id}); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		if err := a.uploadPhoto(ctx, photo); err != nil {
			slog.Error("upload avatar", "error", err)
			return errPhotoUnavailable
		}
		return nil
	})
}

func wishlistAvatarURL(listPath string, photoID *string) *string {
	if photoID == nil {
		return nil
	}
	url := listPath + "/avatar/" + *photoID
	return &url
}

func (a api) saveWishlistAvatar(w http.ResponseWriter, r *http.Request, userID int64) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	if r.Method == http.MethodDelete {
		return noContent(w, a.wishlists.SetAvatar(r.Context(), userID, id, nil, nil))
	}
	return noContent(w, a.uploadAvatar(w, r, userID, func(photoID string, upload photos.Upload) error {
		return a.wishlists.SetAvatar(r.Context(), userID, id, &photoID, upload)
	}))
}

func (a api) wishlistAvatar(w http.ResponseWriter, r *http.Request, userID int64) error {
	photo := r.PathValue("photo")
	if !validPhotoID(photo) {
		return errPhotoNotFound
	}
	var err error
	if token := r.PathValue("token"); token != "" {
		err = a.wishlists.SharedAvatar(r.Context(), userID, token, photo)
	} else {
		id, pathErr := pathID(r, "id")
		if pathErr != nil {
			return pathErr
		}
		err = a.wishlists.OwnAvatar(r.Context(), userID, id, photo)
	}
	if err != nil {
		return err
	}
	return a.streamPhoto(w, r, photo)
}
