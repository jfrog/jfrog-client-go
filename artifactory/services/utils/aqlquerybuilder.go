package utils

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/exp/slices"

	"github.com/jfrog/jfrog-client-go/utils"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
)

const spaceEncoding = "%20"

// errTransitiveMultiRepoMsg is shared by both pattern-based and build-with-pattern AQL
// builders so the validation and its error text stay in lockstep.
const errTransitiveMultiRepoMsg = "when searching or downloading with the transitive setting, the pattern must include a single repository only, meaning wildcards are allowed only after the first slash"

var specialAqlCharacters = map[rune]string{
	'/':  "%2F",
	'\\': "%5C",
	'|':  "%7C",
	'*':  "%2A",
	'?':  "%3F",
	'\'': "%22",
	':':  "%3A",
	';':  "%3B",
	'%':  "%25",
}

// Returns an AQL body string to search file in Artifactory by pattern, according the specified arguments requirements.
func CreateAqlBodyForSpecWithPattern(params *CommonParams) (string, error) {
	searchPattern := prepareSourceSearchPattern(params.Pattern, params.Target)
	repoPathFileTriples, singleRepo, err := createRepoPathFileTriples(searchPattern, params.Recursive)
	if err != nil {
		return "", err
	}
	if params.Transitive && !singleRepo {
		return "", errorutils.CheckErrorf(errTransitiveMultiRepoMsg)
	}
	includeRoot := strings.Count(searchPattern, "/") < 2
	triplesSize := len(repoPathFileTriples)

	propsQueryPart, err := buildPropsQueryPart(params.Props, params.ExcludeProps)
	if err != nil {
		return "", err
	}
	itemTypeQuery := buildItemTypeQueryPart(params)
	nePath := buildNePathPart(triplesSize == 0 || includeRoot)
	excludeQuery, err := buildExcludeQueryPart(params, triplesSize == 0 || params.Recursive, params.Recursive)
	if err != nil {
		return "", err
	}
	releaseBundle, err := buildReleaseBundleQuery(params)
	if err != nil {
		return "", err
	}

	json := fmt.Sprintf(`{%s"$or":[`, propsQueryPart+itemTypeQuery+nePath+excludeQuery+releaseBundle)

	// Get archive search parameters
	archivePathFilePairs := createArchiveSearchParams(params)

	json += handleRepoPathFileTriples(repoPathFileTriples, archivePathFilePairs, triplesSize) + "]}"
	return json, nil
}

func createArchiveSearchParams(params *CommonParams) []RepoPathFile {
	var archivePathFilePairs []RepoPathFile

	if params.ArchiveEntries != "" {
		archiveSearchPattern := prepareSearchPattern(params.ArchiveEntries, false)
		archivePathFilePairs = createPathFilePairs("", archiveSearchPattern, true)
	}

	return archivePathFilePairs
}

// Handle building aql query when having PathFilePairs
func handleRepoPathFileTriples(pathFilePairs []RepoPathFile, archivePathFilePairs []RepoPathFile, pathPairSize int) string {
	var query string
	archivePathPairSize := len(archivePathFilePairs)

	for i := 0; i < pathPairSize; i++ {
		if archivePathPairSize > 0 {
			query += handleArchiveSearch(pathFilePairs[i], archivePathFilePairs)
		} else {
			query += buildInnerQueryPart(pathFilePairs[i])
		}

		if i+1 < pathPairSize {
			query += ","
		}
	}

	return query
}

// Handle building aql query including archive search
func handleArchiveSearch(triple RepoPathFile, archivePathFilePairs []RepoPathFile) string {
	var query string
	archivePathPairSize := len(archivePathFilePairs)
	for i := 0; i < archivePathPairSize; i++ {
		query += buildInnerArchiveQueryPart(triple, archivePathFilePairs[i].path, archivePathFilePairs[i].file)

		if i+1 < archivePathPairSize {
			query += ","
		}
	}
	return query
}

// createAqlBodyForBuildArtifacts builds the AQL body for build artifacts with no pattern or
// exclusions. Safe wrapper: the underlying function only errors on user-supplied input, which
// is nil here.
func createAqlBodyForBuildArtifacts(builds []Build) string {
	body, _ := createAqlBodyForBuildArtifactsWithExclusions(builds, nil)
	return body
}

// createAqlBodyForBuildArtifactsWithExclusions builds the AQL body for build artifacts.
// When a non-trivial pattern is supplied, its repo/path/name triples are included in the AQL
// so Artifactory performs the match server-side; this preserves virtual-repo resolution that
// a client-side string compare on the result's Repo cannot do.
func createAqlBodyForBuildArtifactsWithExclusions(builds []Build, params *CommonParams) (string, error) {
	items := buildClauseItems(builds, "artifact")
	buildOr := fmt.Sprintf(`"$or":[%s]`, strings.Join(items, ","))

	excludeQuery, err := maybeBuildExcludeQuery(params)
	if err != nil {
		return "", err
	}

	patternOr, err := buildPatternFilterForBuildArtifacts(params)
	if err != nil {
		return "", err
	}
	if patternOr != "" {
		return fmt.Sprintf(`{%s"$and":[{%s},{%s}]}`, excludeQuery, buildOr, patternOr), nil
	}
	return fmt.Sprintf(`{%s%s}`, excludeQuery, buildOr), nil
}

// buildPatternFilterForBuildArtifacts returns an AQL "$or" clause matching the pattern's
// repo/path/name triples, or an empty string when no non-trivial pattern is supplied. Callers
// compose it with the build-name/build-number filter under "$and".
func buildPatternFilterForBuildArtifacts(params *CommonParams) (string, error) {
	if params == nil || params.Pattern == "" || params.Pattern == "*" {
		return "", nil
	}
	searchPattern := prepareSourceSearchPattern(params.Pattern, params.Target)
	triples, singleRepo, err := createRepoPathFileTriples(searchPattern, params.Recursive)
	if err != nil {
		return "", err
	}
	if params.Transitive && !singleRepo {
		return "", errorutils.CheckErrorf(errTransitiveMultiRepoMsg)
	}
	if len(triples) == 0 {
		return "", nil
	}
	return fmt.Sprintf(`"$or":[%s]`, handleRepoPathFileTriples(triples, nil, len(triples))), nil
}

// createAqlBodyForBuildDependencies builds the AQL body for build dependencies with no
// exclusions. Safe wrapper: the underlying function only errors on user-supplied exclusions,
// which are nil here.
func createAqlBodyForBuildDependencies(builds []Build) string {
	body, _ := createAqlBodyForBuildDependenciesWithExclusions(builds, nil)
	return body
}

// createAqlBodyForBuildDependenciesWithExclusions builds the AQL body for build dependencies.
// Matches the error-propagation behavior of its artifact-side sibling so malformed exclusions
// surface consistently on both paths.
func createAqlBodyForBuildDependenciesWithExclusions(builds []Build, params *CommonParams) (string, error) {
	items := buildClauseItems(builds, "dependency")
	excludeQuery, err := maybeBuildExcludeQuery(params)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`{%s"$or":[%s]}`, excludeQuery, strings.Join(items, ",")), nil
}

// buildClauseItems returns the per-build AQL clauses used inside the outer "$or". kind is
// either "artifact" or "dependency" and selects the AQL domain prefix.
func buildClauseItems(builds []Build, kind string) []string {
	items := make([]string, 0, len(builds))
	for _, b := range builds {
		items = append(items, fmt.Sprintf(
			`{"$and":[{"%s.module.build.name":"%s","%s.module.build.number":"%s"}]}`,
			kind, b.BuildName, kind, b.BuildNumber,
		))
	}
	return items
}

// maybeBuildExcludeQuery returns the exclusion AQL fragment for params (with trailing comma,
// as consumed by callers) or an empty string when there are no exclusions. params may be nil.
func maybeBuildExcludeQuery(params *CommonParams) (string, error) {
	if params == nil || len(params.GetExclusions()) == 0 {
		return "", nil
	}
	return buildExcludeQueryPart(params, true, params.Recursive)
}

func createAqlQueryForBuild(includeQueryPart string, artifactsQuery bool, builds []Build) string {
	var queryBody string
	if artifactsQuery {
		queryBody = createAqlBodyForBuildArtifacts(builds)
	} else {
		queryBody = createAqlBodyForBuildDependencies(builds)
	}
	itemsPart := `items.find(%s)%s`
	return fmt.Sprintf(itemsPart, queryBody, includeQueryPart)
}

// noinspection GoUnusedExportedFunction
func CreateAqlQueryForYarn(npmName, npmVersion string) string {
	itemsPart :=
		`items.find({` +
			`"@npm.name":"%s",` +
			`"$or": [` +
			// sometimes the npm.version in the repository is written with "v" prefix, so we search both syntaxes
			`{"@npm.version":"%[2]s"},` +
			`{"@npm.version":"v%[2]s"}` +
			`]` +
			`})%s`
	return fmt.Sprintf(itemsPart, npmName, npmVersion, buildIncludeQueryPart([]string{"name", "repo", "path", "actual_sha1", "actual_md5", "sha256"}))
}

func CreateAqlQueryForPypi(repo, file string) string {
	itemsPart :=
		`items.find({` +
			`"repo": "%s",` +
			`"$or": [{` +
			`"$and":[{` +
			`"path": {"$match": "*"},` +
			`"name": {"$match": "%s"}` +
			`}]` +
			`}]` +
			`})%s`
	return fmt.Sprintf(itemsPart, repo, file, buildIncludeQueryPart([]string{"name", "repo", "path", "actual_md5", "actual_sha1", "sha256"}))
}

// noinspection GoUnusedExportedFunction
func CreateAqlQueryForBuildInfoJson(project, buildName, buildNumber, timestamp string) string {
	if project == "" {
		project = "artifactory"
	} else {
		project = encodeForBuildInfoRepository(project)
	}
	itemsPart :=
		`items.find({
			"repo": "%s",
			"path": {
				"$match": "%s"
			},
			"name": {
				"$match": "%s-%s.json"
			}
		})%s`
	return fmt.Sprintf(itemsPart, project+"-build-info", encodeForBuildInfoRepository(buildName), encodeForBuildInfoRepository(buildNumber), timestamp, buildIncludeQueryPart([]string{"name", "repo", "path", "actual_sha1", "actual_md5"}))
}

func encodeForBuildInfoRepository(value string) string {
	results := ""
	for _, char := range value {
		if unicode.IsSpace(char) {
			char = ' '
		}
		if encoding, exist := specialAqlCharacters[char]; exist {
			results += encoding
		} else {
			results += string(char)
		}
	}
	slashEncoding := specialAqlCharacters['/']
	results = strings.ReplaceAll(results, slashEncoding+" ", slashEncoding+spaceEncoding)
	results = strings.ReplaceAll(results, " "+slashEncoding, spaceEncoding+slashEncoding)
	return results
}

func CreateAqlQueryForLatestCreated(repo, path string) string {
	return createAqlQueryForLatestCreated(File, repo, path)
}

func CreateAqlQueryForLatestCreatedFolder(repo, path string) string {
	return createAqlQueryForLatestCreated(Folder, repo, path)
}

func createAqlQueryForLatestCreated(itemType ResultItemType, repo, path string) string {
	itemsPart :=
		`items.find({` +
			`"type": "%s",` +
			`"repo": "%s",` +
			`"path": {"$match": "%s"}` +
			`})` +
			`.sort({%s})` +
			`.limit(1)`
	return fmt.Sprintf(itemsPart, itemType, repo, path, buildSortQueryPart([]string{"created"}, "desc"))
}

func prepareSearchPattern(pattern string, repositoryExists bool) string {
	addWildcardIfNeeded(&pattern, repositoryExists)
	// Remove parenthesis
	pattern = strings.ReplaceAll(pattern, "(", "")
	pattern = strings.ReplaceAll(pattern, ")", "")
	return pattern
}

func buildPropsQueryPart(props, excludeProps string) (string, error) {
	propsQuery := ""
	properties, err := ParseProperties(props)
	if err != nil {
		return "", err
	}
	for key, values := range properties.ToMap() {
		propsQuery += buildKeyAllValQueryPart(key, values) + `,`
	}

	excludePropsQuery := ""
	excludeProperties, err := ParseProperties(excludeProps)
	if err != nil {
		return "", err
	}
	excludePropsLen := excludeProperties.KeysLen()
	if excludePropsLen > 0 {
		excludePropsQuery = `"$or":[`
		for key, values := range excludeProperties.ToMap() {
			for _, value := range values {
				excludePropsQuery += `{` + buildExcludedKeyValQueryPart(key, value) + `},`
			}
		}
		excludePropsQuery = strings.TrimSuffix(excludePropsQuery, ",") + `],`
	}
	return propsQuery + excludePropsQuery, nil
}

func buildKeyValQueryPart(key string, propValues []string) string {
	var items []string
	for _, value := range propValues {
		items = append(items, fmt.Sprintf(`{"@%s":%s}`, key, getAqlValue(value)))
	}
	return `"$or":[` + strings.Join(items, ",") + "]"
}

func buildKeyAllValQueryPart(key string, propValues []string) string {
	var items []string
	for _, value := range propValues {
		items = append(items, fmt.Sprintf(`{"@%s":%s}`, key, getAqlValue(value)))
	}
	return `"$and":[` + strings.Join(items, ",") + "]"
}

func buildExcludedKeyValQueryPart(key string, value string) string {
	return fmt.Sprintf(`"@%s":{"$ne":%s}`, key, getAqlValue(value))
}

func buildItemTypeQueryPart(params *CommonParams) string {
	if params.IncludeDirs {
		return `"type":"any",`
	}
	return ""
}

func buildNePathPart(includeRoot bool) string {
	if !includeRoot {
		return `"path":{"$ne":"."},`
	}
	return ""
}

func buildInnerQueryPart(triple RepoPathFile) string {
	conditions := make([]string, 0, 3)
	// Below Condition will handle to not include the unnecessary n.repo = ? or n.repo = ? or n.repo = ? or
	// n.repo = ? or n.repo = ? or n.repo = ? or n.repo if repo is similar to "*" or "**", in the AQL query
	if triple.repo != "" && triple.repo != "*" && triple.repo != "**" {
		conditions = append(conditions, fmt.Sprintf(`"repo":%s`, getAqlValue(triple.repo)))
	}
	conditions = append(conditions, fmt.Sprintf(`"path":%s`, getAqlValue(triple.path)))
	conditions = append(conditions, fmt.Sprintf(`"name":%s`, getAqlValue(triple.file)))
	innerConditions := strings.Join(conditions, ",")
	return fmt.Sprintf(`{"$and":[{%s}]}`, innerConditions)
}

func buildInnerArchiveQueryPart(triple RepoPathFile, archivePath, archiveName string) string {
	innerQueryPattern := `{"$and":` +
		`[{` +
		`"repo":%s,` +
		`"path":%s,` +
		`"name":%s,` +
		`"archive.entry.path":%s,` +
		`"archive.entry.name":%s` +
		`}]}`
	return fmt.Sprintf(innerQueryPattern, getAqlValue(triple.repo), getAqlValue(triple.path), getAqlValue(triple.file), getAqlValue(archivePath), getAqlValue(archiveName))
}

func buildExcludeQueryPart(params *CommonParams, useLocalPath, recursive bool) (string, error) {
	excludeQuery := ""
	var excludeTriples []RepoPathFile
	for _, exclusion := range params.GetExclusions() {
		repoPathFileTriples, _, err := createRepoPathFileTriples(prepareSearchPattern(exclusion, true), recursive)
		if err != nil {
			return "", err
		}
		excludeTriples = append(excludeTriples, repoPathFileTriples...)
	}

	if params.ExcludedOnly {
		// The excluded-only query uses a top-level "$and", which would clash with the one of the bundle query.
		if params.Bundle != "" {
			return "", errorutils.CheckErrorf("the excluded-only search cannot be combined with a release bundle")
		}
		return buildExcludedOnlyQueryPart(excludeTriples, useLocalPath), nil
	}

	for _, excludeTriple := range excludeTriples {
		excludePath := excludeTriple.path
		if !useLocalPath && excludePath == "." {
			excludePath = "*"
		}
		excludeRepoStr := ""

		// repo="*" may cause an error to be returned from Artifactory in transitive search.
		if excludeTriple.repo != "" && excludeTriple.repo != "*" {
			excludeRepoStr = fmt.Sprintf(`"repo":{"$nmatch":"%s"},`, excludeTriple.repo)
		}
		excludeQuery += fmt.Sprintf(`"$or":[{%s"path":{"$nmatch":"%s"},"name":{"$nmatch":"%s"}}],`, excludeRepoStr, excludePath, excludeTriple.file)
	}
	return excludeQuery, nil
}

// buildExcludedOnlyQueryPart is the positive twin of the exclusion query: it keeps only the items
// that match at least one exclusion. Each condition is wrapped in an explicit "$and", because AQL
// does not treat several fields in one "$or" element as a logical AND.
func buildExcludedOnlyQueryPart(excludeTriples []RepoPathFile, useLocalPath bool) string {
	if len(excludeTriples) == 0 {
		return ""
	}
	elements := make([]string, 0, len(excludeTriples))
	for _, triple := range excludeTriples {
		path := triple.path
		if !useLocalPath && path == "." {
			path = "*"
		}
		conditions := make([]string, 0, 3)
		if triple.repo != "" && triple.repo != "*" {
			conditions = append(conditions, fmt.Sprintf(`{"repo":{"$match":"%s"}}`, triple.repo))
		}
		conditions = append(conditions,
			fmt.Sprintf(`{"path":{"$match":"%s"}}`, path),
			fmt.Sprintf(`{"name":{"$match":"%s"}}`, triple.file))
		elements = append(elements, fmt.Sprintf(`{"$and":[%s]}`, strings.Join(conditions, ",")))
	}
	return fmt.Sprintf(`"$and":[{"$or":[%s]}],`, strings.Join(elements, ","))
}

func buildReleaseBundleQuery(params *CommonParams) (string, error) {
	bundleName, bundleVersion, err := ParseNameAndVersion(params.Bundle, false)
	if bundleName == "" || err != nil {
		return "", err
	}
	itemsPart := `"$and":` +
		`[{` +
		`"release_artifact.release.name":%s,` +
		`"release_artifact.release.version":%s` +
		`}],`
	return fmt.Sprintf(itemsPart, getAqlValue(bundleName), getAqlValue(bundleVersion)), nil
}

// Creates a list of basic required return fields. The list will include the sortBy field if needed.
// If 'includePropertiesInAql' returns false, the "property" field won't be included.
func getQueryReturnFields(specFile *CommonParams, requiredArtifactProps RequiredArtifactProps) []string {
	var returnFields []string
	if len(specFile.Include) > 0 {
		returnFields = getQueryReturnFieldsWithInclude(specFile.Include)
	} else {
		returnFields = []string{"name", "repo", "path", "actual_md5", "actual_sha1", "sha256", "size", "type", "modified", "created"}
	}
	if includePropertiesInAql(specFile, requiredArtifactProps) {
		// If any prop is needed we just add all the properties to the result.
		return append(returnFields, "property")
	}
	// Sort does not work when property is in the include section. In this case, properties are fetched in a later stage.
	return appendMissingFields(specFile.SortBy, returnFields)
}

// Returns true if the main AQL query should include all the properties of the found items.
// When it returns false and properties are required, they are fetched by a separate query.
func includePropertiesInAql(specFile *CommonParams, requiredArtifactProps RequiredArtifactProps) bool {
	if requiredArtifactProps == NONE || !includePropertiesInAqlForSpec(specFile) {
		return false
	}
	// A download needs only the symlink properties. Including "property" makes Artifactory join the item
	// properties table into the main query, which can be very slow on large instances (RTECO-1596), so they are
	// fetched separately. Build filtering reads the build properties of the results, so it keeps them.
	return requiredArtifactProps != SYMLINK || specFile.Build != ""
}

func getQueryReturnFieldsWithInclude(includedQuery []string) []string {
	returnFields := []string{"name", "repo", "path"}
	for i := range includedQuery {
		equal := false
		for j := range returnFields {
			if includedQuery[i] == returnFields[j] {
				equal = true
				break
			}
		}
		if !equal {
			returnFields = append(returnFields, includedQuery[i])
		}
	}
	return returnFields
}

// If specFile includes sortBy or limit, the produced AQL won't include property in the include section.
// This due to an Artifactory limitation related to using these flags with props in an AQL statement.
// Meaning - the result won't contain properties.
func includePropertiesInAqlForSpec(specFile *CommonParams) bool {
	return len(specFile.SortBy) == 0 && specFile.Limit <= 0
}

func appendMissingFields(fields []string, defaultFields []string) []string {
	for _, field := range fields {
		if !slices.Contains(defaultFields, field) {
			defaultFields = append(defaultFields, field)
		}
	}
	return defaultFields
}

func prepareFieldsForQuery(fields []string) []string {
	// Since a slice is basically a pointer, we don't want to modify the underlying fields array because it might be used again (like in delete service)
	// We will create new slice with the quoted values and will return it.
	var queryFields []string
	for _, val := range fields {
		queryFields = append(queryFields, `"`+val+`"`)
	}
	return queryFields
}

// Creates an aql query from a spec file.
func BuildQueryFromSpecFile(specFile *CommonParams, requiredArtifactProps RequiredArtifactProps) string {
	aqlBody := specFile.Aql.ItemsFind
	query := fmt.Sprintf(`items.find(%s)%s`, aqlBody, buildIncludeQueryPart(getQueryReturnFields(specFile, requiredArtifactProps)))
	query = appendSortQueryPart(specFile, query)
	query = appendOffsetQueryPart(specFile, query)
	query = appendTransitiveQueryPart(specFile, query)
	query = appendLimitQueryPart(specFile, query)
	return query
}

func appendOffsetQueryPart(specFile *CommonParams, query string) string {
	if specFile.Offset > 0 {
		query = fmt.Sprintf(`%s.offset(%s)`, query, strconv.Itoa(specFile.Offset))
	}
	return query
}

func appendLimitQueryPart(specFile *CommonParams, query string) string {
	if specFile.Limit > 0 {
		query = fmt.Sprintf(`%s.limit(%s)`, query, strconv.Itoa(specFile.Limit))
	}
	return query
}

func appendSortQueryPart(specFile *CommonParams, query string) string {
	if len(specFile.SortBy) > 0 {
		query = fmt.Sprintf(`%s.sort({%s})`, query, buildSortQueryPart(specFile.SortBy, specFile.SortOrder))
	}
	return query
}

func appendTransitiveQueryPart(specFile *CommonParams, query string) string {
	if specFile.Transitive {
		query = fmt.Sprintf(`%s.transitive()`, query)
	}
	return query
}

func buildSortQueryPart(sortFields []string, sortOrder string) string {
	if sortOrder == "" {
		sortOrder = "asc"
	}
	return fmt.Sprintf(`"$%s":[%s]`, sortOrder, strings.Join(prepareFieldsForQuery(sortFields), `,`))
}

func createPropsQuery(aqlBody, propKey string, propValues []string) string {
	propKeyValQueryPart := buildKeyValQueryPart(propKey, propValues)
	propsQuery :=
		`items.find({` +
			`"$and":[%s,{%s}]` +
			`})%s`
	return fmt.Sprintf(propsQuery, aqlBody, propKeyValQueryPart, buildIncludeQueryPart([]string{"name", "repo", "path", "actual_md5", "actual_sha1", "sha256", "size", "property"}))
}

// Creates a query for the items found by the spec's AQL body that have the symlink.dest property.
// symlink.destsha1 is only set together with symlink.dest, so one criterion finds all the symlinks.
// It doesn't include "property": that adds an outer join with the item properties table (RTECO-1596). The criterion
// alone is checked per item through the properties index. The symlink properties of the found items, usually few or
// none, are fetched separately. The checksums and size are included because merging the properties into a 0-byte item
// (a symlink is uploaded as an empty file) also copies them.
// It is transitive when the main query is, so symlinks that only the transitive search finds are also found.
func createSymlinkItemsQuery(specFile *CommonParams) string {
	symlinkItemsQuery := `items.find({"$and":[%s,{"@%s":{"$match":"*"}}]})%s`
	query := fmt.Sprintf(symlinkItemsQuery, specFile.Aql.ItemsFind, ArtifactorySymlink,
		buildIncludeQueryPart([]string{"name", "repo", "path", "actual_md5", "actual_sha1", "sha256", "size"}))
	return appendTransitiveQueryPart(specFile, query)
}

func buildIncludeQueryPart(fieldsToInclude []string) string {
	fieldsToInclude = prepareFieldsForQuery(fieldsToInclude)
	return fmt.Sprintf(`.include(%s)`, strings.Join(fieldsToInclude, `,`))
}

// Optimization - If value is a wildcard pattern, return `{"$match":"value"}`. Otherwise, return `"value"`.
func getAqlValue(val string) string {
	var aqlValuePattern string
	if strings.Contains(val, "*") {
		aqlValuePattern = `{"$match":"%s"}`
	} else {
		aqlValuePattern = `"%s"`
	}
	return fmt.Sprintf(aqlValuePattern, val)
}

func prepareSourceSearchPattern(pattern, target string) string {
	addWildcardIfNeeded(&pattern, true)
	pattern = utils.RemovePlaceholderParentheses(pattern, target)
	return pattern
}

func addWildcardIfNeeded(pattern *string, repositoryExists bool) {
	if strings.HasSuffix(*pattern, "/") || (*pattern == "" && repositoryExists) {
		*pattern += "*"
	}
}
