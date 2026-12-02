package apperr

// UploadLimitError is a transient PUT admission refusal, not a disk failure.
type UploadLimitError struct{}

func (*UploadLimitError) Error() string {
	return "上传请求过多，请稍后重试"
}
