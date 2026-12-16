package domain

// Code is one of the client's whitelisted error codes.
type Code string

const (
	CodeInvalidBody      Code = "INVALID_BODY"
	CodeValidationFailed Code = "VALIDATION_FAILED"
	CodeNotFound         Code = "NOT_FOUND"
	CodeConflict         Code = "CONFLICT"
	// CodeInternal is not in the client whitelist: a 500 is an uncertain write the
	// client must reconcile, never a retry.
	CodeInternal Code = "INTERNAL"
)

// Error is a business rejection the client can show: a code and a Vietnamese message.
// It never carries financial data.
type Error struct {
	Code    Code
	Message string
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

// HTTPStatus is the status the v1 client expects for each code.
func (c Code) HTTPStatus() int {
	switch c {
	case CodeInvalidBody:
		return 400
	case CodeValidationFailed:
		return 422
	case CodeNotFound:
		return 404
	case CodeConflict:
		return 409
	}
	return 500
}

func NewError(code Code, message string) *Error { return &Error{Code: code, Message: message} }

// Approved Vietnamese copy copied from the mock ledger so the client sees the same messages.
const (
	MsgInvalidBody     = "Dữ liệu yêu cầu không hợp lệ."
	MsgAmount          = "Nhập số tiền nguyên lớn hơn 0."
	MsgDate            = "Chọn ngày giao dịch hợp lệ."
	MsgSourceAccount   = "Chọn tài khoản đang hoạt động."
	MsgTargetAccount   = "Chọn tài khoản đích đang hoạt động và khác nguồn."
	MsgFee             = "Phí chuyển tiền không hợp lệ."
	MsgFeeCategory     = "Chọn danh mục phí đang hoạt động."
	MsgDuplicateID     = "ID giao dịch bị trùng hoặc dành riêng."
	MsgPrecision       = "Tổng giá trị dữ liệu vượt giới hạn số nguyên VND an toàn của prototype. Hãy giảm số tiền."
	MsgNotFound        = "Không tìm thấy dữ liệu."
	MsgUnsupportedKind = "Loại giao dịch không hợp lệ."
	MsgUnsupportedEdit = "Không thể chỉnh sửa giao dịch gốc."
	MsgUnsupported     = "Loại lệnh này chưa được hỗ trợ."
	MsgStaleRevision   = "Dữ liệu đã thay đổi. Hãy tải lại trước khi tiếp tục."
	MsgKeyMismatch     = "Mã giao dịch đã được dùng cho một yêu cầu khác."
	MsgInternal        = "Yêu cầu API không thành công."
)
