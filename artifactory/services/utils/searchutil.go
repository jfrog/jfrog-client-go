package utils

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"reflect"
	"strconv"
	"strings"
	"sync"

	buildinfo "github.com/jfrog/build-info-go/entities"
	"github.com/jfrog/gofrog/version"

	clientutils "github.com/jfrog/jfrog-client-go/utils"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
	"github.com/jfrog/jfrog-client-go/utils/io/content"
	"github.com/jfrog/jfrog-client-go/utils/io/fileutils"
	"github.com/jfrog/jfrog-client-go/utils/log"
)

type RequiredArtifactProps int

// This enum defines which properties are required in the result of the aql.
// For example, when performing a copy/move command - the props are not needed, so we set RequiredArtifactProps to NONE.
const (
	ALL RequiredArtifactProps = iota
	SYMLINK
	NONE
)

// Use this function when searching by build without pattern or aql.
// Collect build artifacts and build dependencies separately, then merge the results into one reader.
// If a pattern is also specified, the pattern is applied server-side via AQL inside
// getBuildArtifactsUsingAql → createAqlBodyForBuildArtifactsWithExclusions. This preserves
// virtual-repo resolution (AQL translates virtual repo names to their backing locals).
func SearchBySpecWithBuild(specFile *CommonParams, flags CommonConf) (readerContent *content.ContentReader, err error) {
	log.Info("Searching items related to a build...")
	buildName, buildNumber, err := GetBuildNameAndNumberFromBuildIdentifier(specFile.Build, specFile.Project, flags)
	if err != nil {
		return nil, err
	}
	aggregatedBuilds, err := getAggregatedBuilds(buildName, buildNumber, specFile.Project, flags)
	if err != nil {
		return nil, err
	}

	// The specified build does not exist, so an empty reader is returned.
	if len(aggregatedBuilds) == 0 {
		return content.NewEmptyContentReader(content.DefaultKey), nil
	}

	var wg sync.WaitGroup
	wg.Add(2)

	// Get build artifacts.
	var artifactsReader *content.ContentReader
	var artErr error
	go func() {
		defer wg.Done()
		if !specFile.ExcludeArtifacts {
			artifactsReader, artErr = getBuildArtifactsForBuildSearch(*specFile, flags, aggregatedBuilds)
		}
	}()

	// Get build dependencies.
	var dependenciesReader *content.ContentReader
	var depErr error
	go func() {
		defer wg.Done()
		if specFile.IncludeDeps {
			dependenciesReader, depErr = getBuildDependenciesForBuildSearch(*specFile, flags, aggregatedBuilds)
		}
	}()

	wg.Wait()
	if artifactsReader != nil {
		defer func(artifactsReader *content.ContentReader) {
			err = errors.Join(err, artifactsReader.Close())
		}(artifactsReader)
	}
	if dependenciesReader != nil {
		defer func(dependenciesReader *content.ContentReader) {
			err = errors.Join(err, dependenciesReader.Close())
		}(dependenciesReader)
	}
	if artErr != nil {
		return nil, artErr
	}
	if depErr != nil {
		return nil, depErr
	}
	readerContent, err = filterBuildArtifactsAndDependencies(artifactsReader, dependenciesReader, specFile, flags, aggregatedBuilds)
	return
}

func getBuildDependenciesForBuildSearch(specFile CommonParams, flags CommonConf, builds []Build) (*content.ContentReader, error) {
	aqlBody, err := createAqlBodyForBuildDependenciesWithExclusions(builds, &specFile)
	if err != nil {
		return nil, err
	}
	specFile.Aql = Aql{ItemsFind: aqlBody}
	executionQuery := BuildQueryFromSpecFile(&specFile, ALL)
	return aqlSearch(executionQuery, flags)
}

func getBuildArtifactsForBuildSearch(specFile CommonParams, flags CommonConf, builds []Build) (*content.ContentReader, error) {
	// When sort or limit is specified, fall back to AQL since the API doesn't support these flags.
	if !includePropertiesInAqlForSpec(&specFile) {
		log.Debug("Sort/limit specified, using AQL for build artifacts search")
		return getBuildArtifactsUsingAql(specFile, flags, builds)
	}

	// When a specific pattern is provided alongside the build, use AQL directly
	if specFile.Pattern != "" && specFile.Pattern != "*" {
		log.Debug("Pattern specified with build, using AQL for build artifacts search")
		return getBuildArtifactsUsingAql(specFile, flags, builds)
	}

	// Try the dedicated build artifacts API first (avoids expensive AQL JOINs).
	log.Debug("Attempting to fetch build artifacts using dedicated API...")
	reader, err := GetBuildArtifacts(builds, specFile.Project, flags)
	if err != nil {
		// API failed — fall back to AQL.
		log.Warn("Build artifacts API failed, falling back to AQL:", err.Error())
		return getBuildArtifactsUsingAql(specFile, flags, builds)
	}

	log.Debug("Successfully fetched build artifacts using dedicated API")
	return reader, nil
}

func getBuildArtifactsUsingAql(specFile CommonParams, flags CommonConf, builds []Build) (*content.ContentReader, error) {
	aqlBody, err := createAqlBodyForBuildArtifactsWithExclusions(builds, &specFile)
	if err != nil {
		return nil, err
	}
	specFile.Aql = Aql{ItemsFind: aqlBody}
	executionQuery := BuildQueryFromSpecFile(&specFile, ALL)
	return aqlSearch(executionQuery, flags)
}

// Search with builds may return duplicated items, as the search is performed by checksums.
// Some are not part of the build and others may be duplicated of the same artifact.
//  1. Save SHA1 values received for build-name.
//  2. Remove artifacts that not are present on the sha1 list
//  3. If we have more than one artifact with the same sha1:
//     3.1 Compare the build-name & build-number among all the artifact with the same sha1.
//
// This will prevent unnecessary search upon all Artifactory:
func filterBuildArtifactsAndDependencies(artifactsReader, dependenciesReader *content.ContentReader, specFile *CommonParams, flags CommonConf, builds []Build) (reader *content.ContentReader, err error) {
	// Check if artifacts have full metadata by peeking at the first item.
	// API-sourced results only contain repo/path/name with no checksums.
	hasMetadata := includePropertiesInAqlForSpec(specFile)
	if hasMetadata && artifactsReader != nil {
		item := new(ResultItem)
		if artifactsReader.NextRecord(item) == nil && item.Actual_Sha1 == "" {
			hasMetadata = false
		}
		artifactsReader.Reset()
	}

	if hasMetadata {
		// Results already contain full metadata — no extra fetch needed.
		mergedReader, err := mergeArtifactsAndDependenciesReaders(artifactsReader, dependenciesReader)
		if err != nil {
			return nil, err
		}
		defer func(innerReader *content.ContentReader) {
			err = errors.Join(err, errorutils.CheckError(innerReader.Close()))
		}(mergedReader)
		buildArtifactsSha1, err := extractSha1FromAqlResponse(mergedReader)
		if err != nil {
			return nil, err
		}
		return filterBuildAqlSearchResults(mergedReader, buildArtifactsSha1, builds)
	}

	// Results are missing metadata (API-sourced or sort/limit AQL). Fetch via property-based AQL.
	var buildNames []string
	for _, build := range builds {
		buildNames = append(buildNames, build.BuildName)
	}
	readerWithProps, err := searchProps(createAqlBodyForBuildArtifacts(builds), "build.name", buildNames, flags)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, errorutils.CheckError(readerWithProps.Close()))
	}()
	artifactsSortedReaderWithProps, err := loadMissingProperties(artifactsReader, readerWithProps)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, errorutils.CheckError(artifactsSortedReaderWithProps.Close()))
	}()
	mergedReader, err := mergeArtifactsAndDependenciesReaders(artifactsSortedReaderWithProps, dependenciesReader)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, errorutils.CheckError(mergedReader.Close()))
	}()
	buildArtifactsSha1, err := extractSha1FromAqlResponse(mergedReader)
	if err != nil {
		return nil, err
	}
	reader, err = filterBuildAqlSearchResults(mergedReader, buildArtifactsSha1, builds)
	return
}

func mergeArtifactsAndDependenciesReaders(artifactsReader, dependenciesReader *content.ContentReader) (*content.ContentReader, error) {
	var readers []*content.ContentReader
	if artifactsReader != nil {
		readers = append(readers, artifactsReader)
	}
	if dependenciesReader != nil {
		readers = append(readers, dependenciesReader)
	}
	return content.MergeReaders(readers, content.DefaultKey)
}

// Perform search by pattern.
func SearchBySpecWithPattern(specFile *CommonParams, flags CommonConf, requiredArtifactProps RequiredArtifactProps) (*content.ContentReader, error) {
	// Create AQL according to spec fields.
	query, err := CreateAqlBodyForSpecWithPattern(specFile)
	if err != nil {
		return nil, err
	}
	specFile.Aql = Aql{ItemsFind: query}
	return SearchBySpecWithAql(specFile, flags, requiredArtifactProps)
}

// Use this function when running Aql with pattern
func SearchBySpecWithAql(specFile *CommonParams, flags CommonConf, requiredArtifactProps RequiredArtifactProps) (reader *content.ContentReader, err error) {
	// Execute the search according to provided aql in specFile.
	var fetchedProps *content.ContentReader
	query := BuildQueryFromSpecFile(specFile, requiredArtifactProps)
	reader, err = aqlSearch(query, flags)
	if err != nil {
		return nil, err
	}
	filteredReader, err := FilterResultsByBuild(specFile, flags, requiredArtifactProps, reader)
	if err != nil {
		return nil, err
	}
	if filteredReader != nil {
		// This one will close the original reader that was used
		// to create the filteredReader (a new pointer will be created by the defer mechanism).
		defer func(readerWithProps *content.ContentReader) {
			err = errors.Join(err, errorutils.CheckError(readerWithProps.Close()))
		}(reader)
		// The new reader assignment will not affect the defer statement.
		reader = filteredReader
	}
	fetchedProps, err = fetchProps(specFile, flags, requiredArtifactProps, reader)
	if fetchedProps != nil {
		// Before returning the new reader, we close the one we used to creat it.
		defer func(reader *content.ContentReader) {
			err = errors.Join(err, errorutils.CheckError(reader.Close()))
		}(reader)
		reader = fetchedProps
		return
	}
	// Returns the open filteredReader or the original reader that returned from the AQL search.
	return
}

// Filter the results by build, if no build found or items to filter, nil will be returned.
func FilterResultsByBuild(specFile *CommonParams, flags CommonConf, requiredArtifactProps RequiredArtifactProps, reader *content.ContentReader) (*content.ContentReader, error) {
	length, err := reader.Length()
	if err != nil {
		return nil, err
	}
	if specFile.Build != "" && length > 0 {
		// If 'includePropertiesInAql' returned true, results contains properties for artifacts.
		resultsArtifactsIncludeProperties := includePropertiesInAql(specFile, requiredArtifactProps)
		return filterAqlSearchResultsByBuild(specFile, reader, flags, resultsArtifactsIncludeProperties)
	}
	return nil, nil
}

// Fetch properties only if:
// 1. Properties weren't included in 'results'.
// AND
// 2. Properties weren't fetched during 'build' filtering
// AND
// 3. 'reader' has items, and the properties query finds some of them.
// Otherwise, nil will be returned and the caller keeps using 'reader'.
func fetchProps(specFile *CommonParams, flags CommonConf, requiredArtifactProps RequiredArtifactProps, reader *content.ContentReader) (r *content.ContentReader, err error) {
	if specFile.Build == "" && requiredArtifactProps != NONE && !includePropertiesInAql(specFile, requiredArtifactProps) {
		var length int
		if length, err = reader.Length(); err != nil || length == 0 {
			// No items, so no properties to fetch.
			return
		}
		var readerWithProps *content.ContentReader
		switch requiredArtifactProps {
		case ALL:
			readerWithProps, err = searchProps(specFile.Aql.ItemsFind, "*", []string{"*"}, flags)
		case SYMLINK:
			readerWithProps, err = searchSymlinkProps(specFile, flags, reader)
		}
		if err != nil {
			return
		}
		if length, err = readerWithProps.Length(); err != nil || length == 0 {
			// No item has the properties (the common case for symlinks), so the original reader is kept as is.
			// Only readerWithProps is closed here: the caller still uses reader.
			err = errors.Join(err, errorutils.CheckError(readerWithProps.Close()))
			return
		}
		defer func() {
			err = errors.Join(err, errorutils.CheckError(reader.Close()))
			err = errors.Join(err, errorutils.CheckError(readerWithProps.Close()))
		}()
		r, err = loadMissingProperties(reader, readerWithProps)
	}
	return
}

// The number of storage API requests sent at the same time for the symlink properties.
const symlinkPropsThreads = 3

// Returns the items of reader that have symlink properties, with these properties.
// The symlinks found by the spec are found by AQL without their properties (see createSymlinkItemsQuery). Only those
// that are also in reader get their symlink properties from the storage API, so a download with --limit doesn't send
// requests for symlinks it doesn't download. Most downloads have no symlinks, so no properties request is sent.
func searchSymlinkProps(specFile *CommonParams, flags CommonConf, reader *content.ContentReader) (*content.ContentReader, error) {
	symlinks, err := searchSymlinkItems(specFile, flags)
	if err != nil || len(symlinks) == 0 {
		return content.NewEmptyContentReader(content.DefaultKey), err
	}
	// Keep the symlinks that are in reader, in its order. Only the symlinks are held in memory, not reader's items.
	var items []*ResultItem
	for item := new(ResultItem); reader.NextRecord(item) == nil; item = new(ResultItem) {
		if symlink, ok := symlinks[item.GetItemRelativePath()]; ok {
			items = append(items, symlink)
			delete(symlinks, item.GetItemRelativePath())
		}
	}
	if err = reader.GetError(); err != nil {
		return nil, err
	}
	reader.Reset()
	props, err := getSymlinksProperties(items, flags)
	if err != nil {
		return nil, err
	}
	writer, err := content.NewContentWriter(content.DefaultKey, true, false)
	if err != nil {
		return nil, err
	}
	for i, item := range items {
		if len(props[i]) == 0 {
			continue
		}
		item.Properties = props[i]
		writer.Write(*item)
	}
	if err = writer.Close(); err != nil {
		return nil, errors.Join(err, writer.RemoveOutputFilePath())
	}
	if writer.IsEmpty() {
		return content.NewEmptyContentReader(content.DefaultKey), nil
	}
	return content.NewContentReader(writer.GetFilePath(), content.DefaultKey), nil
}

// Returns the items found by the spec that have symlink properties, without their properties, by their relative path.
// Items with an unsafe path are left out: the download rejects them, and their path must not be put in a request URL.
func searchSymlinkItems(specFile *CommonParams, flags CommonConf) (symlinks map[string]*ResultItem, err error) {
	symlinkItems, err := ExecAqlSaveToFile(createSymlinkItemsQuery(specFile), flags)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, errorutils.CheckError(symlinkItems.Close()))
	}()
	symlinks = make(map[string]*ResultItem)
	for item := new(ResultItem); symlinkItems.NextRecord(item) == nil; item = new(ResultItem) {
		if !isSafeStoragePath(item) {
			log.Debug("Skipping the symlink properties of an item with an unsafe path:", item.GetItemRelativePath())
			continue
		}
		symlinks[item.GetItemRelativePath()] = item
	}
	return symlinks, symlinkItems.GetError()
}

// Returns the symlink properties of each item, in the items' order, using up to symlinkPropsThreads parallel requests.
func getSymlinksProperties(items []*ResultItem, flags CommonConf) ([][]Property, error) {
	props := make([][]Property, len(items))
	errs := make([]error, len(items))
	indexes := make(chan int)
	var wg sync.WaitGroup
	for range min(symlinkPropsThreads, len(items)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range indexes {
				props[i], errs[i] = getSymlinkProperties(items[i].GetItemRelativePath(), flags)
			}
		}()
	}
	for i := range items {
		indexes <- i
	}
	close(indexes)
	wg.Wait()
	return props, errors.Join(errs...)
}

// Returns true if the item's repository, path and name can be put in a storage API URL as is: no "." or ".." segments,
// no empty segments, no backslashes and no NUL characters.
func isSafeStoragePath(item *ResultItem) bool {
	segments := []string{item.Repo, item.Name}
	if item.Path != "." {
		segments = append(segments, strings.Split(item.Path, "/")...)
	}
	for _, segment := range segments {
		if segment == "" || segment == "." || segment == ".." || strings.ContainsAny(segment, "/\\\x00") {
			return false
		}
	}
	return true
}

// Returns the symlink properties of the item at itemPath ("repo/path/name"), using the storage API.
func getSymlinkProperties(itemPath string, flags CommonConf) ([]Property, error) {
	storageUrl, err := clientutils.BuildUrl(flags.GetArtifactoryDetails().GetUrl(), "api/storage/"+itemPath,
		map[string]string{"properties": ArtifactorySymlink + "," + SymlinkSha1})
	if err != nil {
		return nil, err
	}
	httpClientsDetails := flags.GetArtifactoryDetails().CreateHttpClientDetails()
	resp, body, _, err := flags.GetJfrogHttpClient().SendGet(storageUrl, true, &httpClientsDetails)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		// The item or its symlink properties were removed after the search. It downloads as a regular file.
		log.Warn("The symlink properties of", itemPath, "were not found. It will be downloaded as a regular file.")
		return nil, nil
	}
	if err = errorutils.CheckResponseStatusWithBody(resp, body, http.StatusOK); err != nil {
		return nil, err
	}
	var itemProps ItemProperties
	if err = errorutils.CheckError(json.Unmarshal(body, &itemProps)); err != nil {
		return nil, err
	}
	var props []Property
	for _, key := range []string{ArtifactorySymlink, SymlinkSha1} {
		for _, value := range itemProps.Properties[key] {
			props = append(props, Property{Key: key, Value: value})
		}
	}
	return props, nil
}

func aqlSearch(aqlQuery string, flags CommonConf) (*content.ContentReader, error) {
	return ExecAqlSaveToFile(aqlQuery, flags)
}

func ExecAql(aqlQuery string, flags CommonConf) (io.ReadCloser, error) {
	client := flags.GetJfrogHttpClient()
	aqlUrl := flags.GetArtifactoryDetails().GetUrl() + "api/search/aql"
	log.Debug("Searching Artifactory using AQL query:\n", aqlQuery)
	httpClientsDetails := flags.GetArtifactoryDetails().CreateHttpClientDetails()
	resp, err := client.SendPostLeaveBodyOpen(aqlUrl, []byte(aqlQuery), &httpClientsDetails)
	if err != nil {
		return nil, err
	}
	if err = errorutils.CheckResponseStatus(resp, http.StatusOK); err != nil {
		return nil, err
	}
	log.Debug("Artifactory response:", resp.Status)
	return resp.Body, err
}

func ExecAqlSaveToFile(aqlQuery string, flags CommonConf) (reader *content.ContentReader, err error) {
	var body io.ReadCloser
	body, err = ExecAql(aqlQuery, flags)
	if err != nil {
		return
	}
	defer func() {
		if body != nil {
			err = errors.Join(err, errorutils.CheckError(body.Close()))
		}
	}()
	log.Debug("Streaming data to file...")
	var filePath string
	filePath, err = streamToFile(body)
	if err != nil {
		return
	}
	log.Debug("Finished streaming data successfully.")
	reader = content.NewContentReader(filePath, content.DefaultKey)
	return
}

// Save the reader output into a temp file.
// return the file path.
func streamToFile(reader io.Reader) (filePath string, err error) {
	var fd *os.File
	bufioReader := bufio.NewReaderSize(reader, 65536)
	fd, err = fileutils.CreateTempFile()
	if err != nil {
		return "", err
	}
	defer func() {
		err = errors.Join(err, errorutils.CheckError(fd.Close()))
	}()
	_, err = io.Copy(fd, bufioReader)
	return fd.Name(), errorutils.CheckError(err)
}

func LogSearchResults(numOfArtifacts int) {
	var msgSuffix = "artifacts."
	if numOfArtifacts == 1 {
		msgSuffix = "artifact."
	}
	log.Info("Found", strconv.Itoa(numOfArtifacts), msgSuffix)
}

type AqlSearchResult struct {
	Results []ResultItem
}

// Implement this interface to allow creating 'content.ContentReader' items which can be used with 'searchutils' functions.
type SearchBasedContentItem interface {
	content.SortableContentItem
	GetItemRelativePath() string
	GetName() string
	GetType() string
}

type ResultItemType string

const (
	File   ResultItemType = "file"
	Folder ResultItemType = "folder"
)

type ResultItem struct {
	Repo        string     `json:"repo,omitempty"`
	Path        string     `json:"path,omitempty"`
	Name        string     `json:"name,omitempty"`
	Created     string     `json:"created,omitempty"`
	Modified    string     `json:"modified,omitempty"`
	Updated     string     `json:"updated,omitempty"`
	CreatedBy   string     `json:"created_by,omitempty"`
	ModifiedBy  string     `json:"modified_by,omitempty"`
	Type        string     `json:"type,omitempty"`
	Actual_Md5  string     `json:"actual_md5,omitempty"`
	Actual_Sha1 string     `json:"actual_sha1,omitempty"`
	Sha256      string     `json:"sha256,omitempty"`
	Depth       int        `json:"depth,omitempty"`
	Size        int64      `json:"size,omitempty"`
	OriginalMd5 string     `json:"original_md5,omitempty"`
	Properties  []Property `json:"properties,omitempty"`
	Stats       []Stat     `json:"stats,omitempty"`
}

type Stat struct {
	Downloaded      string      `json:"downloaded,omitempty"`
	Downloads       json.Number `json:"downloads,omitempty"`
	DownloadedBy    string      `json:"downloaded_by,omitempty"`
	RemoteDownloads json.Number `json:"remote_downloads,omitempty"`
}

func (item ResultItem) GetSortKey() string {
	if item.Type == string(Folder) {
		return appendFolderSuffix(item.GetItemRelativePath())
	}
	return item.GetItemRelativePath()
}

func (item ResultItem) GetName() string {
	return item.Name
}

func (item ResultItem) GetType() string {
	return item.Type
}

func (item ResultItem) GetItemRelativePath() string {
	if item.Path == "." {
		return path.Join(item.Repo, item.Name)
	}
	url := path.Join(item.Repo, item.Path, item.Name)
	if item.Type == string(Folder) {
		url = appendFolderSuffix(url)
	}
	return url
}

// Returns "item.Repo/item.Path/".
func (item ResultItem) GetItemRelativeLocation() string {
	return path.Join(item.Repo, item.Path) + "/"
}

func (item *ResultItem) ToArtifact() buildinfo.Artifact {
	// Multi-arch container push callers (jfrog-cli-artifactory OCI
	// buildinfo.createPushBuildProperties) reach ToArtifact on the
	// zero-value element of a nil ResultItem pointer when the
	// manifest-digest SHA lookup misses in Artifactory. The previous
	// code then SIGSEGV'd on item.Name and took the whole build down.
	// Return a zero Artifact instead so the caller sees an empty
	// result and can handle it as "no matching artifact" upstream.
	if item == nil {
		return buildinfo.Artifact{}
	}
	return buildinfo.Artifact{
		Name: item.Name,
		Checksum: buildinfo.Checksum{
			Sha1:   item.Actual_Sha1,
			Md5:    item.Actual_Md5,
			Sha256: item.Sha256,
		},
		OriginalDeploymentRepo: item.Repo,
		Path:                   path.Join(item.Path, item.Name),
	}
}

func (item *ResultItem) ToDependency() buildinfo.Dependency {
	return buildinfo.Dependency{
		Id: item.Name,
		Checksum: buildinfo.Checksum{
			Sha1:   item.Actual_Sha1,
			Md5:    item.Actual_Md5,
			Sha256: item.Sha256,
		},
	}
}

type AqlSearchResultItemFilter func(SearchBasedContentItem, *content.ContentReader) (*content.ContentReader, error)

func (item *ResultItem) GetProperty(key string) string {
	for _, prop := range item.Properties {
		if prop.Key == key {
			return prop.Value
		}
	}
	return ""
}

func FilterBottomChainResults(readerRecord SearchBasedContentItem, reader *content.ContentReader) (resultReader *content.ContentReader, err error) {
	writer, err := content.NewContentWriter(content.DefaultKey, true, false)
	if err != nil {
		return nil, err
	}
	defer func(writer *content.ContentWriter) {
		err = errors.Join(err, errorutils.CheckError(writer.Close()))
	}(writer)

	// Get the expected record type from the reader.
	recordType := reflect.ValueOf(readerRecord).Type()

	var temp string
	for newRecord := (reflect.New(recordType)).Interface(); reader.NextRecord(newRecord) == nil; newRecord = (reflect.New(recordType)).Interface() {
		resultItem, ok := newRecord.(SearchBasedContentItem)
		if !ok {
			return nil, errorutils.CheckErrorf("reader record is not search-based.")
		}

		if resultItem.GetName() == "." {
			continue
		}
		rPath := resultItem.GetItemRelativePath()
		if !strings.HasSuffix(rPath, "/") {
			rPath += "/"
		}
		if temp == "" || !strings.HasPrefix(temp, rPath) {
			writer.Write(resultItem)
			temp = rPath
		}
	}
	if err = reader.GetError(); err != nil {
		return nil, err
	}
	reader.Reset()
	resultReader = content.NewContentReader(writer.GetFilePath(), writer.GetArrayKey())
	return
}

// Reduce the amount of items by saving only the shortest item path for each unique path e.g.:
// a | a/b | c | e/f -> a | c | e/f
func FilterTopChainResults(readerRecord SearchBasedContentItem, reader *content.ContentReader) (resultReader *content.ContentReader, err error) {
	writer, err := content.NewContentWriter(content.DefaultKey, true, false)
	if err != nil {
		return nil, err
	}
	defer func(writer *content.ContentWriter) {
		err = errors.Join(err, errorutils.CheckError(writer.Close()))
	}(writer)

	// Get the expected record type from the reader.
	recordType := reflect.ValueOf(readerRecord).Type()

	var prevFolder string
	for newRecord := (reflect.New(recordType)).Interface(); reader.NextRecord(newRecord) == nil; newRecord = (reflect.New(recordType)).Interface() {
		resultItem, ok := newRecord.(SearchBasedContentItem)
		if !ok {
			return nil, errorutils.CheckErrorf("reader record is not search-based.")
		}

		if resultItem.GetName() == "." {
			continue
		}
		rPath := resultItem.GetItemRelativePath()
		if resultItem.GetType() == string(Folder) && !strings.HasSuffix(rPath, "/") {
			rPath += "/"
		}
		if prevFolder == "" || !strings.HasPrefix(rPath, prevFolder) {
			writer.Write(resultItem)
			if resultItem.GetType() == string(Folder) {
				prevFolder = rPath
			}
		}
	}
	if err = reader.GetError(); err != nil {
		return nil, err
	}
	reader.Reset()
	resultReader = content.NewContentReader(writer.GetFilePath(), writer.GetArrayKey())
	return
}

func ReduceTopChainDirResult(readerRecord SearchBasedContentItem, searchResults *content.ContentReader) (*content.ContentReader, error) {
	return ReduceDirResult(readerRecord, searchResults, true, FilterTopChainResults)
}

func ReduceBottomChainDirResult(readerRecord SearchBasedContentItem, searchResults *content.ContentReader) (*content.ContentReader, error) {
	return ReduceDirResult(readerRecord, searchResults, false, FilterBottomChainResults)
}

// Reduce Dir results by using the resultsFilter.
func ReduceDirResult(readerRecord SearchBasedContentItem, searchResults *content.ContentReader, ascendingOrder bool, resultsFilter AqlSearchResultItemFilter) (reader *content.ContentReader, err error) {
	sortedFile, err := content.SortContentReader(readerRecord, searchResults, ascendingOrder)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, errorutils.CheckError(sortedFile.Close()))
	}()
	reader, err = resultsFilter(readerRecord, sortedFile)
	return
}

func DisableTransitiveSearchIfNotAllowed(params *CommonParams, artifactoryVersion *version.Version) {
	transitiveSearchMinVersion := "7.17.0"
	if params.Transitive && !artifactoryVersion.AtLeast(transitiveSearchMinVersion) {
		log.Info(fmt.Sprintf("Transitive search is available on Artifactory version %s or higher. Installed Artifactory version: %s. Transitive option is ignored.",
			transitiveSearchMinVersion, artifactoryVersion.GetVersion()))
		params.Transitive = false
	}
}

func appendFolderSuffix(folderPath string) string {
	if !strings.HasSuffix(folderPath, "/") {
		folderPath += "/"
	}
	return folderPath
}
