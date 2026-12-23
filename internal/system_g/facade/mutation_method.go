package facade

// PartialUpdateMethod identifies an operation that changes supplied fields
// without replacing the whole resource.
type PartialUpdateMethod interface{ PartialUpdate() bool }

// PathInputMethod reports whether an input is a URL path segment, which an empty value cannot form.
type PathInputMethod interface{ InPath(input string) bool }

// EmptyInputStatement names the available inputs whose value is empty. An empty value is supplied,
// except where a method needs it as a path segment.
type EmptyInputStatement interface{ Empty() []string }
