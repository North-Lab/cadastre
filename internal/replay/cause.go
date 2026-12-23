package replay

import "slices"

// Cause is why two answers differ. People write causes in files of accepted
// differences, so a cause keeps its text.
type Cause string

const (
	NoAnswerFromOld      Cause = "no-answer-from-old"
	NoAnswerFromNew      Cause = "no-answer-from-new"
	NoAnswerFromBoth     Cause = "no-answer-from-both"
	BlockedByOld         Cause = "blocked-by-old"
	BlockedByNew         Cause = "blocked-by-new"
	BlockedDifferently   Cause = "blocked-differently"
	ErrorFromOld         Cause = "error-from-old"
	ErrorFromNew         Cause = "error-from-new"
	ErrorFromBoth        Cause = "error-from-both"
	MissingNameOnOld     Cause = "missing-name-on-old"
	MissingNameOnNew     Cause = "missing-name-on-new"
	MissingRecordsOnOld  Cause = "missing-records-on-old"
	MissingRecordsOnNew  Cause = "missing-records-on-new"
	DifferentLocalAnswer Cause = "different-local-answer"
	DifferentAnswer      Cause = "different-answer"

	// These are expected, and no difference to act on.
	rotatingAddresses Cause = "rotating-public-addresses"
	otherAliases      Cause = "other-aliases"
	goneWhenAsked     Cause = "gone-when-asked-again"

	same Cause = ""
)

type causeText struct {
	cause Cause
	title string
}

// causes has every cause that can be accepted, in the order of the report.
var causes = []causeText{
	{NoAnswerFromOld, "No answer from only the old server"},
	{NoAnswerFromNew, "No answer from only the new server"},
	{NoAnswerFromBoth, "No answer from either server, so nothing was compared"},
	{BlockedByOld, "Blocked by only the old server"},
	{BlockedByNew, "Blocked by only the new server"},
	{BlockedDifferently, "Blocked by both servers, with different answers"},
	{ErrorFromOld, "Error from only the old server"},
	{ErrorFromNew, "Error from only the new server"},
	{ErrorFromBoth, "Error from both servers, so nothing was compared"},
	{MissingNameOnOld, "Name missing on only the old server"},
	{MissingNameOnNew, "Name missing on only the new server"},
	{MissingRecordsOnOld, "Name without records of the type on only the old server"},
	{MissingRecordsOnNew, "Name without records of the type on only the new server"},
	{DifferentLocalAnswer, "Different local answer"},
	{DifferentAnswer, "Different answer"},
}

var expectedCauses = []causeText{
	{rotatingAddresses, "rotating public addresses"},
	{otherAliases, "the same records through other aliases"},
	{goneWhenAsked, "gone when asked again"},
}

func (c Cause) isExpected() bool {
	return slices.ContainsFunc(expectedCauses, func(e causeText) bool { return e.cause == c })
}

// isAboutValues reports whether the values are the difference, so that others
// are a new one.
func (c Cause) isAboutValues() bool { return c == DifferentLocalAnswer || c == DifferentAnswer }
