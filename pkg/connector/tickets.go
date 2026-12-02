package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	pbjira "github.com/conductorone/baton-jira/pb/c1/connector/v2"
	"github.com/conductorone/baton-jira/pkg/client"
	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
	"github.com/conductorone/baton-sdk/pkg/pagination"
	sdkTicket "github.com/conductorone/baton-sdk/pkg/types/ticket"
	"github.com/grpc-ecosystem/go-grpc-middleware/logging/zap/ctxzap"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	jira "github.com/conductorone/go-jira/v2/cloud"
)

const (
	componentsFieldID  = "components"
	fixVersionsFieldID = "fixVersions"
	versionsFieldID    = "versions"
)

// projectScopedCustomFieldIDs have allowed values that are the same for every issue type in a project.
var projectScopedCustomFieldIDs = map[string]bool{
	componentsFieldID:  true,
	fixVersionsFieldID: true,
	versionsFieldID:    true,
}

// ticketSchemaPageToken is the ListTicketSchemas pagination cursor: project offset + issue-type index.
// Statuses carries the current project's statuses across a resume so a project split across
// multiple calls by pairCap doesn't refetch them for every remaining page.
type ticketSchemaPageToken struct {
	ProjectOffset      int `json:"project_offset,omitempty"`
	ProjectPageSize    int `json:"project_page_size,omitempty"`
	ProjectIndexInPage int `json:"project_index,omitempty"`
	// ProjectIndexID is project.ID at ProjectIndexInPage when this token was stashed, used to detect a resume window that shifted rather than just shrank.
	ProjectIndexID string             `json:"project_index_id,omitempty"`
	IssueTypeIndex int                `json:"issue_type_index,omitempty"`
	Statuses       []*v2.TicketStatus `json:"statuses,omitempty"`
}

// issueTypePairsPerPage returns the per-call cap on issue-type pairs processed by ListTicketSchemas.
func (j *Jira) issueTypePairsPerPage() int {
	if j.maxIssueTypePairsPerPage > 0 {
		return j.maxIssueTypePairsPerPage
	}
	return defaultMaxIssueTypePairsPerPage
}

func marshalTicketSchemaPageToken(tok ticketSchemaPageToken) (string, error) {
	data, err := json.Marshal(tok)
	if err != nil {
		return "", fmt.Errorf("baton-jira: failed to marshal ticket schema page token: %w", err)
	}
	return string(data), nil
}

// filterSchemaIssueTypes returns the issue types ListTicketSchemas builds schemas for.
func filterSchemaIssueTypes(issueTypes []jira.IssueType) []jira.IssueType {
	filtered := make([]jira.IssueType, 0, len(issueTypes))
	for _, issueType := range issueTypes {
		if issueType.Name == "Epic" || issueType.Name == "Bug" {
			continue
		}
		if issueType.Subtask {
			continue
		}
		filtered = append(filtered, issueType)
	}
	return filtered
}

var ignoreRequiredSystem = map[string]bool{
	"issuetype":            true,
	resourceTypeProject.Id: true,
	"assignee":             true,
	"summary":              true,
	"reporter":             true,
}

type TicketManager interface {
	GetTicket(ctx context.Context, ticketId string) (*v2.Ticket, annotations.Annotations, error)
	CreateTicket(ctx context.Context, ticket *v2.Ticket, schema *v2.TicketSchema) (*v2.Ticket, annotations.Annotations, error)
	GetTicketSchema(ctx context.Context, schemaID string) (*v2.TicketSchema, annotations.Annotations, error)
	ListTicketSchemas(ctx context.Context, pToken *pagination.Token) ([]*v2.TicketSchema, string, annotations.Annotations, error)
}

// Format is projectKey:issueID.
type ProjectKeyIssueTypeIDSchemaID struct {
	ProjectKey  string
	IssueTypeID string
}

func (p ProjectKeyIssueTypeIDSchemaID) String() string {
	return fmt.Sprintf("%s:%s", p.ProjectKey, p.IssueTypeID)
}

func (p *ProjectKeyIssueTypeIDSchemaID) Parse(schemaID string) error {
	schemaIDParts := strings.Split(schemaID, ":")
	if len(schemaIDParts) != 2 {
		return errors.New("invalid schemaID format, expected 'projectKey:issueTypeID'")
	}
	p.ProjectKey = schemaIDParts[0]
	p.IssueTypeID = schemaIDParts[1]
	return nil
}

type JiraName struct {
	Name string `json:"name,omitempty"`
}

// example https://developer.atlassian.com/server/jira/platform/jira-rest-api-example-create-issue-7897248/
func (j *Jira) customFieldSchemaToMetaField(field *v2.TicketCustomField) (interface{}, error) {
	if field == nil {
		return nil, nil
	}

	type JiraPickerStruct struct {
		Id string `json:"id"`
	}
	switch v := field.GetValue().(type) {
	case *v2.TicketCustomField_StringValue:
		strValue := v.StringValue.GetValue()
		if len(strValue) == 0 {
			return nil, nil
		}

		typ := GeCustomFieldTypeAnnotation(field.Annotations)

		switch typ {
		case jira.TypeUser:
			return jira.User{
				AccountID: strValue,
			}, nil
		case jira.TypeGroup:
			return JiraName{
				Name: strValue,
			}, nil
		case jira.TypeNumber:
			v, err := strconv.Atoi(strValue)
			if err != nil {
				return nil, err
			}
			return v, nil
		}
		return strValue, nil

	case *v2.TicketCustomField_StringValues:
		return v.StringValues.GetValues(), nil
	case *v2.TicketCustomField_BoolValue:
		return v.BoolValue.GetValue(), nil
	case *v2.TicketCustomField_TimestampValue:
		// must be in ISO 8601 date time format (RFC3339)
		// https://support.atlassian.com/cloud-automation/docs/advanced-field-editing-using-json/
		// -> Date time picker custom field
		return v.TimestampValue.GetValue().AsTime().Format(time.RFC3339), nil
	case *v2.TicketCustomField_PickStringValue:
		return v.PickStringValue.GetValue(), nil
	case *v2.TicketCustomField_PickMultipleStringValues:
		return v.PickMultipleStringValues.GetValues(), nil
	case *v2.TicketCustomField_PickObjectValue:
		if v.PickObjectValue.GetValue() != nil {
			return &JiraPickerStruct{
				Id: v.PickObjectValue.GetValue().GetId(),
			}, nil
		}
	case *v2.TicketCustomField_PickMultipleObjectValues:
		pickObjects := []*JiraPickerStruct{}
		for _, value := range v.PickMultipleObjectValues.GetValues() {
			pickObjects = append(pickObjects, &JiraPickerStruct{Id: value.GetId()})
		}
		return pickObjects, nil
	default:
		return false, errors.New("error: unknown custom field type")
	}

	return nil, nil
}

func (j *Jira) getJiraStatusesForProject(ctx context.Context, projectId string) ([]jira.JiraStatus, error) {
	var jiraStatuses []jira.JiraStatus
	statusOffset := 0
	statusMaxResults := 100

	for {
		// Fetch statuses here and pass in to schemaForProject
		statuses, resp, err := j.client.Jira().Status.SearchStatusesPaginated(ctx,
			jira.WithStartAt(statusOffset),
			jira.WithMaxResults(statusMaxResults),
			jira.WithStatusCategory("DONE"),
			jira.WithProjectId(projectId))
		if err != nil {
			var statusCode *int
			if resp != nil {
				statusCode = &resp.StatusCode
			}
			return nil, wrapError(err, fmt.Sprintf(
				"error getting statuses for project (projectId: %s, statusCategory: DONE, startAt: %d, maxResults: %d)",
				projectId, statusOffset, statusMaxResults), statusCode)
		}

		jiraStatuses = append(jiraStatuses, statuses...)

		statusOffset += resp.MaxResults
		if statusOffset >= resp.Total {
			break
		}
	}

	return jiraStatuses, nil
}

func (j *Jira) schemaForProjectIssueType(
	ctx context.Context,
	project *jira.Project,
	issueType *jira.IssueType,
	statuses []*v2.TicketStatus,
	includeProjectInName bool,
	projectFieldCache map[string][]*v2.TicketCustomFieldObjectValue,
) (*v2.TicketSchema, error) {
	customFieldsMap := make(map[string]*v2.TicketCustomField)

	issueTypeCustomFields, err := j.getCustomFieldsForIssueType(ctx, project.ID, issueType, projectFieldCache)
	if err != nil {
		return nil, fmt.Errorf("baton-jira: error getting custom fields for issue type %s in project %s: %w", issueType.ID, project.ID, err)
	}

	for _, cf := range issueTypeCustomFields {
		customFieldsMap[cf.GetId()] = cf
	}

	projectKeySchemaID := &ProjectKeyIssueTypeIDSchemaID{
		ProjectKey:  project.Key,
		IssueTypeID: issueType.ID,
	}
	schemaId := projectKeySchemaID.String()

	displayName := issueType.Name

	if includeProjectInName {
		displayName = fmt.Sprintf("%s (%s)", displayName, project.Key)
	}

	projectAnno := &pbjira.JCIssueTypeProject{
		ProjectId:   project.ID,
		ProjectName: project.Name,
		ProjectKey:  project.Key,
	}

	ret := &v2.TicketSchema{
		Id:           schemaId,
		DisplayName:  displayName,
		CustomFields: customFieldsMap,
		Annotations:  annotations.New(projectAnno),
		Statuses:     statuses,
	}

	return ret, nil
}

// getCustomFieldsForIssueType fetches create-meta fields for one (project, issue_type) pair.
func (j *Jira) getCustomFieldsForIssueType(
	ctx context.Context,
	projectId string,
	issueType *jira.IssueType,
	projectFieldCache map[string][]*v2.TicketCustomFieldObjectValue,
) ([]*v2.TicketCustomField, error) {
	customFields := make([]*v2.TicketCustomField, 0)

	issueFields, err := j.GetIssueTypeFields(ctx, projectId, issueType.ID, &jira.GetQueryIssueTypeOptions{
		MaxResults: 100,
		StartAt:    0,
	})
	if err != nil {
		return nil, err
	}

	for _, field := range issueFields {
		// TODO(lauren) remove custom?
		if !field.Required {
			if field.Schema.Custom == "" && field.FieldId != componentsFieldID {
				continue
			}
		} else {
			if _, ok := ignoreRequiredSystem[field.FieldId]; ok {
				continue
			}
		}

		if projectFieldCache != nil && projectScopedCustomFieldIDs[field.FieldId] {
			allowedValues, ok := projectFieldCache[field.FieldId]
			if !ok {
				allowedValues = buildAllowedValues(field)
				if len(allowedValues) > 0 {
					projectFieldCache[field.FieldId] = allowedValues
				}
			}
			customFields = append(customFields, convertMetadataFieldToCustomField(field, allowedValues))
			continue
		}

		customFields = append(customFields, convertMetadataFieldToCustomField(field, buildAllowedValues(field)))
	}

	return customFields, nil
}

func (j *Jira) GetIssueTypeFields(ctx context.Context, projectKey, issueTypeId string, opts *jira.GetQueryIssueTypeOptions) ([]*jira.MetaDataFields, error) {
	allMetaFields := make([]*jira.MetaDataFields, 0)

	for {
		issueFields, resp, err := j.client.Jira().Issue.GetCreateMetaIssueType(ctx, projectKey, issueTypeId, opts)
		if err != nil {
			var statusCode *int
			if resp != nil {
				statusCode = &resp.StatusCode
			}
			return nil, wrapError(err, "error getting issue type fields", statusCode)
		}

		allMetaFields = append(allMetaFields, issueFields...)

		if len(allMetaFields) >= resp.Total || opts == nil {
			break
		}

		opts.StartAt += len(allMetaFields)
	}

	return allMetaFields, nil
}

// buildAllowedValues converts a metadata field's allowed choices to the SDK's object-value type.
func buildAllowedValues(metaDataField *jira.MetaDataFields) []*v2.TicketCustomFieldObjectValue {
	var allowedValues []*v2.TicketCustomFieldObjectValue
	for _, choice := range metaDataField.AllowedValues {
		displayName := choice.Name
		if displayName == "" {
			displayName = choice.Value
		}
		allowedValues = append(allowedValues, &v2.TicketCustomFieldObjectValue{
			Id:          string(choice.Id),
			DisplayName: displayName,
		})
	}
	return allowedValues
}

// convertMetadataFieldToCustomField builds a custom field for metaDataField using allowedValues.
func convertMetadataFieldToCustomField(metaDataField *jira.MetaDataFields, allowedValues []*v2.TicketCustomFieldObjectValue) *v2.TicketCustomField {
	var customField *v2.TicketCustomField

	hasAllowedValues := len(allowedValues) > 0
	isMultiSelect := metaDataField.Schema.Items != ""

	id := metaDataField.Key

	switch metaDataField.Schema.Type {
	case jira.TypeString:
		customField = sdkTicket.StringFieldSchema(id, metaDataField.Name, metaDataField.Required)
	case jira.TypeArray:
		switch {
		case isMultiSelect && hasAllowedValues:
			customField = sdkTicket.PickMultipleObjectValuesFieldSchema(id, metaDataField.Name, metaDataField.Required, allowedValues)
		case isMultiSelect && !hasAllowedValues:
			if metaDataField.Schema.Items == "component" {
				customField = sdkTicket.PickMultipleObjectValuesFieldSchema(id, metaDataField.Name, metaDataField.Required, allowedValues)
			} else {
				customField = sdkTicket.StringsFieldSchema(id, metaDataField.Name, metaDataField.Required)
			}
		case !isMultiSelect && hasAllowedValues:
			customField = sdkTicket.PickObjectValueFieldSchema(id, metaDataField.Name, metaDataField.Required, allowedValues)
		default:
			customField = sdkTicket.StringFieldSchema(id, metaDataField.Name, metaDataField.Required)
		}
	case jira.TypeDate, jira.TypeDateTime:
		customField = sdkTicket.TimestampFieldSchema(id, metaDataField.Name, metaDataField.Required)
	case jira.TypeNumber:
		// TODO(lauren) use number field type
		customField = sdkTicket.StringFieldSchema(id, metaDataField.Name, metaDataField.Required)
	case jira.TypeObject, jira.TypeGroup, jira.TypeUser, jira.TypeOption:
		if hasAllowedValues {
			customField = sdkTicket.PickObjectValueFieldSchema(id, metaDataField.Name, metaDataField.Required, allowedValues)
		} else {
			customField = sdkTicket.StringFieldSchema(id, metaDataField.Name, metaDataField.Required)
		}
	default:
		// Default to string, even if its not we this field would still be required to create a ticket
		customField = sdkTicket.StringFieldSchema(id, metaDataField.Name, metaDataField.Required)
	}
	customFieldAnno := &pbjira.CustomField{Type: metaDataField.Schema.Type}
	customField.Annotations = annotations.New(customFieldAnno)
	return customField
}

func (j *Jira) ListTicketSchemas(ctx context.Context, p *pagination.Token) ([]*v2.TicketSchema, string, annotations.Annotations, error) {
	l := ctxzap.Extract(ctx)

	var tok ticketSchemaPageToken
	if p != nil && p.Token != "" {
		if err := json.Unmarshal([]byte(p.Token), &tok); err != nil {
			return nil, "", nil, fmt.Errorf("baton-jira: invalid ticket schema page token: %w", err)
		}
	}

	// /project/search clamps maxResults server-side, so only honor a smaller caller size
	// when starting a fresh window. A resume mid-window must refetch the exact same window
	// that the stashed ProjectIndexInPage was computed against, regardless of what page size
	// the caller sends on the resuming call (C1's driver shrinks it as it nears a result cap).
	projectPageSize := tok.ProjectPageSize
	if projectPageSize <= 0 {
		projectPageSize = resourcePageSize
		if p != nil && p.Size > 0 && p.Size < resourcePageSize {
			projectPageSize = p.Size
		}
	}

	projects, resp, err := j.client.Jira().Project.Find(ctx, jira.WithStartAt(tok.ProjectOffset), jira.WithMaxResults(projectPageSize), jira.WithExpand("issueTypes"), jira.WithKeys(j.projectKeys...))
	if err != nil {
		var statusCode *int
		if resp != nil {
			statusCode = &resp.StatusCode
		}
		return nil, "", nil, wrapError(err, "failed to get projects", statusCode)
	}

	// resp.Total is always 0 here, so use short-count to detect the last page.
	isLastProjectPage := isLastPage(len(projects), projectPageSize)

	multipleProjects := len(projects) > 1 || tok.ProjectOffset > 0 || !isLastProjectPage

	pairCap := j.issueTypePairsPerPage()

	var ret []*v2.TicketSchema
	pairsProcessed := 0
	projectIndex := tok.ProjectIndexInPage
	issueTypeIndex := tok.IssueTypeIndex
	resumedProjectIndex := tok.ProjectIndexInPage

	if projectIndex > 0 || tok.ProjectIndexID != "" {
		outOfBounds := projectIndex >= len(projects)
		identityMismatch := tok.ProjectIndexID != "" && !outOfBounds && projects[projectIndex].ID != tok.ProjectIndexID

		if outOfBounds || identityMismatch {
			relocated := -1
			if tok.ProjectIndexID != "" {
				for i, proj := range projects {
					if proj.ID == tok.ProjectIndexID {
						relocated = i
						break
					}
				}
			}

			switch {
			case relocated >= 0:
				// Relocate rather than trusting the stale index, which may now point at a different project.
				l.Debug(
					"ticket schema project window shifted on resume, relocating stashed project",
					zap.Int("project_offset", tok.ProjectOffset),
					zap.Int("stashed_project_index", projectIndex),
					zap.Int("resolved_project_index", relocated),
					zap.String("project_id", tok.ProjectIndexID),
				)

				projectIndex = relocated
				resumedProjectIndex = relocated

			case outOfBounds:
				// Nothing left in this window to process; advance past it.
				l.Debug(
					"ticket schema project window shrank on resume, advancing to next window",
					zap.Int("project_offset", tok.ProjectOffset),
					zap.Int("stashed_project_index", projectIndex),
					zap.String("stashed_project_id", tok.ProjectIndexID),
					zap.Int("returned_project_count", len(projects)),
				)

				nextPageToken, err := marshalTicketSchemaPageToken(ticketSchemaPageToken{
					ProjectOffset: tok.ProjectOffset + len(projects),
				})
				if err != nil {
					return nil, "", nil, err
				}

				return ret, nextPageToken, nil, nil

			default:
				// The stashed project is gone, but other projects still sit at/after this index;
				// process the window from here as fresh rather than skipping the rest of it.
				l.Debug(
					"ticket schema stashed project not found on resume, resuming window from current index",
					zap.Int("project_offset", tok.ProjectOffset),
					zap.Int("stashed_project_index", projectIndex),
					zap.String("stashed_project_id", tok.ProjectIndexID),
				)

				issueTypeIndex = 0
				resumedProjectIndex = -1
			}
		}
	}

	nextPageTokenAt := func(projectIndex, issueTypeIndex int, statuses []*v2.TicketStatus) (string, error) {
		return marshalTicketSchemaPageToken(ticketSchemaPageToken{
			ProjectOffset: tok.ProjectOffset,
			// Lock in the window size this call fetched, so the resume that consumes this
			// token refetches the identical window instead of one sized off its own p.Size.
			ProjectPageSize:    projectPageSize,
			ProjectIndexInPage: projectIndex,
			ProjectIndexID:     projects[projectIndex].ID,
			IssueTypeIndex:     issueTypeIndex,
			Statuses:           statuses,
		})
	}

	for projectIndex < len(projects) {
		project := projects[projectIndex]
		issueTypes := filterSchemaIssueTypes(project.IssueTypes)

		if issueTypeIndex >= len(issueTypes) {
			projectIndex++
			issueTypeIndex = 0
			continue
		}

		// Check the cap before fetching statuses to avoid wasted work.
		if pairsProcessed >= pairCap {
			// This project wasn't fetched this call, so there's nothing to stash.
			nextPageToken, err := nextPageTokenAt(projectIndex, issueTypeIndex, nil)
			if err != nil {
				return nil, "", nil, err
			}
			return ret, nextPageToken, nil, nil
		}

		var statuses []*v2.TicketStatus
		if projectIndex == resumedProjectIndex && len(tok.Statuses) > 0 {
			statuses = tok.Statuses
		} else {
			var statusesErr error
			statuses, statusesErr = j.getTicketStatuses(ctx, project.ID)
			if statusesErr != nil {
				return nil, "", nil, wrapError(statusesErr, fmt.Sprintf(
					"failed to get ticket statuses for project %s (projectId: %s)",
					project.Key, project.ID), nil)
			}
		}

		projectFieldCache := make(map[string][]*v2.TicketCustomFieldObjectValue)

		for issueTypeIndex < len(issueTypes) {
			if pairsProcessed >= pairCap {
				// Still mid-project: stash statuses so the next call skips refetching them.
				nextPageToken, err := nextPageTokenAt(projectIndex, issueTypeIndex, statuses)
				if err != nil {
					return nil, "", nil, err
				}
				return ret, nextPageToken, nil, nil
			}

			issueType := issueTypes[issueTypeIndex]

			schema, err := j.schemaForProjectIssueType(ctx, &project, &issueType, statuses, multipleProjects, projectFieldCache)
			if err != nil {
				// 4xx: customer config, skip and continue. Everything else propagates.
				switch status.Code(err) {
				case codes.NotFound:
					l.Debug(
						"issue type has no create-meta fields for project, skipping",
						zap.Error(err),
						zap.String("issue_type", issueType.ID),
						zap.String("issue_type_name", issueType.Name),
						zap.String("project", project.Key),
					)
				case codes.PermissionDenied, codes.Unauthenticated:
					l.Debug(
						"token lacks access to create-meta fields for project, skipping issue type",
						zap.Error(err),
						zap.String("issue_type", issueType.ID),
						zap.String("issue_type_name", issueType.Name),
						zap.String("project", project.Key),
					)
				default:
					return nil, "", nil, err
				}
				schema = nil
			}

			if schema != nil {
				ret = append(ret, schema)
			}
			issueTypeIndex++
			pairsProcessed++
		}

		projectIndex++
		issueTypeIndex = 0
	}

	if !isLastProjectPage {
		nextPageToken, err := marshalTicketSchemaPageToken(ticketSchemaPageToken{
			ProjectOffset: tok.ProjectOffset + len(projects),
		})
		if err != nil {
			return nil, "", nil, err
		}
		return ret, nextPageToken, nil, nil
	}

	return ret, "", nil, nil
}

func (j *Jira) getTicketStatuses(ctx context.Context, projectID string) ([]*v2.TicketStatus, error) {
	statuses, err := j.getJiraStatusesForProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	ret := make([]*v2.TicketStatus, 0, len(statuses))
	for _, status := range statuses {
		ret = append(ret, &v2.TicketStatus{
			Id:          status.Id,
			DisplayName: status.Name,
		})
	}

	return ret, nil
}

func (j *Jira) GetTicketSchema(ctx context.Context, schemaID string) (*v2.TicketSchema, annotations.Annotations, error) {
	projectKeyIssueTypeID := &ProjectKeyIssueTypeIDSchemaID{}
	err := projectKeyIssueTypeID.Parse(schemaID)
	if err != nil {
		return nil, nil, err
	}

	project, err := j.client.GetProjectForTicket(ctx, projectKeyIssueTypeID.ProjectKey)
	if err != nil {
		return nil, nil, err
	}

	issueType := findIssueTypeFromProject(project, projectKeyIssueTypeID.IssueTypeID)
	if issueType == nil {
		return nil, nil, errors.New("issueType not found")
	}

	statuses, err := j.getTicketStatuses(ctx, project.ID)
	if err != nil {
		return nil, nil, err
	}

	ret, err := j.schemaForProjectIssueType(ctx, project, issueType, statuses, false, make(map[string][]*v2.TicketCustomFieldObjectValue))
	if err != nil {
		return nil, nil, err
	}

	return ret, nil, nil
}

func (j *Jira) issueToTicket(ctx context.Context, issue *jira.Issue) (*v2.Ticket, error) {
	if issue.Fields == nil {
		return nil, errors.New("issue has no fields")
	}

	issueURL, err := j.generateIssueURL(ctx, issue.Key)
	if err != nil {
		return nil, err
	}

	ret := &v2.Ticket{
		Id:          issue.ID,
		DisplayName: issue.Fields.Summary,
		Description: issue.Fields.Description,
		Type: &v2.TicketType{
			Id:          issue.Fields.Type.ID,
			DisplayName: issue.Fields.Type.Name,
		},
		Status: &v2.TicketStatus{
			Id:          issue.Fields.Status.ID,
			DisplayName: issue.Fields.Status.Name,
		},
		Labels:    issue.Fields.Labels,
		CreatedAt: timestamppb.New(time.Time(issue.Fields.Created)),
		UpdatedAt: timestamppb.New(time.Time(issue.Fields.Updated)),
		Url:       issueURL,
	}

	if issue.Fields.Assignee != nil {
		if assignee, err := userResource(ctx, issue.Fields.Assignee); err == nil && assignee != nil {
			ret.Assignees = []*v2.Resource{assignee}
		}
	}

	if issue.Fields.Reporter != nil {
		if reporter, err := userResource(ctx, issue.Fields.Reporter); err == nil && reporter != nil {
			ret.Reporter = reporter
		}
	}

	return ret, nil
}

func (j *Jira) GetTicket(ctx context.Context, ticketId string) (*v2.Ticket, annotations.Annotations, error) {
	issue, _, err := j.client.Jira().Issue.Get(ctx, ticketId, nil)
	if err != nil {
		return nil, nil, err
	}

	if issue == nil {
		return nil, nil, errors.New("issue not found")
	}

	ret, err := j.issueToTicket(ctx, issue)
	if err != nil {
		return nil, nil, err
	}

	return ret, nil, nil
}

// This is returning nil for annotations.
func (j *Jira) CreateTicket(ctx context.Context, ticket *v2.Ticket, schema *v2.TicketSchema) (*v2.Ticket, annotations.Annotations, error) {
	ticketOptions := []FieldOption{
		WithStatus(ticket.GetStatus().GetId()),
		WithDescription(ticket.GetDescription()),
		WithLabels(ticket.GetLabels()...),
	}

	ticketFields := ticket.GetCustomFields()

	var projectKey string
	var issueTypeID string

	projectAnno := GetProjectAnnotation(schema.Annotations)
	if projectAnno == nil {
		// If no projectAnnotation assume schema id is project
		// Because the config schema may have not been updated
		projectKey = schema.Id
	} else {
		projectKeyIssueTypeID := &ProjectKeyIssueTypeIDSchemaID{}
		err := projectKeyIssueTypeID.Parse(schema.Id)
		if err != nil {
			return nil, nil, err
		}
		projectKey = projectKeyIssueTypeID.ProjectKey
		issueTypeID = projectKeyIssueTypeID.IssueTypeID
		// This could use projectAnno.ProjectKey but the former schemaID is the projectKey so using
		// this for consistency
	}

	for id, cf := range schema.GetCustomFields() {
		switch id {
		case resourceTypeProject.Id:
			continue
		case "issue_type":
			// If issueTypeID is empty, the config has not been updated to use issue type as schema
			// So issue type is still stored in the custom fields
			if issueTypeID == "" {
				issueType, err := sdkTicket.GetPickObjectValue(ticketFields[id])
				if err != nil {
					return nil, nil, err
				}
				issueTypeID = issueType.GetId()
			}
		default:
			metaFieldValue, err := j.customFieldSchemaToMetaField(ticketFields[id])
			if err != nil {
				return nil, nil, err
			}

			// The ticket doesn't have this key set, so we skip it
			if metaFieldValue == nil {
				continue
			}

			ticketOptions = append(ticketOptions, WithCustomField(cf.GetId(), metaFieldValue))
		}
	}

	if issueTypeID == "" {
		return nil, nil, errors.New("error: unable to create ticket, issue type is required")
	}

	ticketOptions = append(ticketOptions, WithType(issueTypeID))

	valid, err := sdkTicket.ValidateTicket(ctx, schema, ticket)
	if err != nil {
		return nil, nil, err
	}
	if !valid {
		return nil, nil, errors.Join(errors.New("error: unable to create ticket, ticket is invalid"), sdkTicket.ErrTicketValidationError)
	}

	iss, err := j.createIssue(ctx, projectKey, ticket.GetDisplayName(), ticketOptions...)
	if err != nil {
		return nil, nil, err
	}

	fullIss, _, err := j.client.Jira().Issue.Get(ctx, iss.ID, nil)
	if err != nil {
		return nil, nil, err
	}

	ret, err := j.issueToTicket(ctx, fullIss)
	if err != nil {
		return nil, nil, err
	}

	return ret, nil, nil
}

func (j *Jira) BulkCreateTickets(ctx context.Context, request *v2.TicketsServiceBulkCreateTicketsRequest) (*v2.TicketsServiceBulkCreateTicketsResponse, error) {
	tickets := make([]*v2.TicketsServiceCreateTicketResponse, 0)
	for _, ticketReq := range request.GetTicketRequests() {
		reqBody := ticketReq.GetRequest()
		ticketBody := &v2.Ticket{
			DisplayName:  reqBody.GetDisplayName(),
			Description:  reqBody.GetDescription(),
			Status:       reqBody.GetStatus(),
			Labels:       reqBody.GetLabels(),
			CustomFields: reqBody.GetCustomFields(),
			RequestedFor: reqBody.GetRequestedFor(),
		}
		ticket, annos, err := j.CreateTicket(ctx, ticketBody, ticketReq.GetSchema())
		// So we can track the external ticket ref annotation
		annos.Merge(ticketReq.GetAnnotations()...)
		var ticketResp *v2.TicketsServiceCreateTicketResponse
		if err != nil {
			ticketResp = &v2.TicketsServiceCreateTicketResponse{Ticket: ticket, Annotations: annos, Error: err.Error()}
		} else {
			ticketResp = &v2.TicketsServiceCreateTicketResponse{Ticket: ticket, Annotations: annos}
		}
		tickets = append(tickets, ticketResp)
	}
	return &v2.TicketsServiceBulkCreateTicketsResponse{Tickets: tickets}, nil
}

func (j *Jira) BulkGetTickets(ctx context.Context, request *v2.TicketsServiceBulkGetTicketsRequest) (*v2.TicketsServiceBulkGetTicketsResponse, error) {
	tickets := make([]*v2.TicketsServiceGetTicketResponse, 0)
	for _, ticketReq := range request.GetTicketRequests() {
		ticket, annos, err := j.GetTicket(ctx, ticketReq.GetId())
		// So we can track the external ticket ref annotation
		annos.Merge(ticketReq.GetAnnotations()...)
		var ticketResp *v2.TicketsServiceGetTicketResponse
		if err != nil {
			ticketResp = &v2.TicketsServiceGetTicketResponse{Ticket: ticket, Annotations: annos, Error: err.Error()}
		} else {
			ticketResp = &v2.TicketsServiceGetTicketResponse{Ticket: ticket, Annotations: annos}
		}
		tickets = append(tickets, ticketResp)
	}
	return &v2.TicketsServiceBulkGetTicketsResponse{Tickets: tickets}, nil
}

type FieldOption func(issue *jira.Issue)

func WithStatus(statusId string) FieldOption {
	return func(issue *jira.Issue) {
		if statusId != "" {
			issue.Fields.Status = &jira.Status{
				ID: statusId,
			}
		}
	}
}

func WithDescription(description string) FieldOption {
	return func(issue *jira.Issue) {
		issue.Fields.Description = description
	}
}

func WithType(id string) FieldOption {
	return func(issue *jira.Issue) {
		issue.Fields.Type = jira.IssueType{
			ID: id,
		}
	}
}

func WithLabels(labels ...string) FieldOption {
	for i, label := range labels {
		labels[i] = strings.ReplaceAll(label, " ", "_")
	}
	return func(issue *jira.Issue) {
		issue.Fields.Labels = labels
	}
}

func WithCustomField(id string, value interface{}) FieldOption {
	return func(issue *jira.Issue) {
		if issue.Fields.Unknowns == nil {
			issue.Fields.Unknowns = make(map[string]interface{})
		}
		issue.Fields.Unknowns[id] = value
	}
}

func (j *Jira) createIssue(ctx context.Context, projectKey string, summary string, opts ...FieldOption) (*jira.Issue, error) {
	l := ctxzap.Extract(ctx)

	i := &jira.Issue{
		Fields: &jira.IssueFields{
			Summary: summary,
			Project: jira.Project{
				Key: projectKey,
			},
		},
	}

	for _, opt := range opts {
		opt(i)
	}

	// Default to 'Task' if no type is provided
	if i.Fields.Type.ID == "" {
		i.Fields.Type = jira.IssueType{
			Name: "Task",
		}
	}

	l.Info("creating issue", zap.Any("issue", i))

	issue, resp, err := j.client.Jira().Issue.Create(ctx, i)
	if err != nil {
		jerr := jira.NewJiraError(resp, err)
		logError(l, jerr, "error creating issue")
		return nil, jerr
	}

	return issue, nil
}

const maxSiteURLAttempts = 3

func (j *Jira) resolveSiteURL(ctx context.Context) string {
	j.siteURLMu.Lock()
	defer j.siteURLMu.Unlock()

	if j.siteURL != "" {
		return j.siteURL
	}
	if j.siteURLAttempts >= maxSiteURLAttempts || ctx.Err() != nil {
		return ""
	}

	l := ctxzap.Extract(ctx)

	info, _, err := j.client.GetServerInfo(ctx)
	if err != nil {
		if ctx.Err() == nil {
			j.siteURLAttempts++
		}
		l.Warn("failed to resolve Jira site URL from serverInfo", zap.Error(err))
		return ""
	}

	siteURL := strings.TrimRight(info.BaseURL, "/")
	if siteURL == "" || client.IsScopedTokenURL(siteURL) {
		j.siteURLAttempts++
		l.Warn("serverInfo returned an unusable Jira site URL", zap.String("base_url", info.BaseURL))
		return ""
	}

	j.siteURL = siteURL
	return j.siteURL
}

func (j *Jira) browseBaseURL(ctx context.Context) string {
	clientURL := j.client.Jira().BaseURL.String()
	if !client.IsScopedTokenURL(clientURL) {
		return clientURL
	}

	if siteURL := j.resolveSiteURL(ctx); siteURL != "" {
		return siteURL
	}

	if j.originalURL != "" && !client.IsScopedTokenURL(j.originalURL) {
		return j.originalURL
	}

	return clientURL
}

func (j *Jira) generateIssueURL(ctx context.Context, issueKey string) (string, error) {
	baseURL, err := url.Parse(j.browseBaseURL(ctx))
	if err != nil {
		return "", err
	}
	baseURL.Path = path.Join("browse", issueKey)
	return baseURL.String(), nil
}

// We don't error if the annotation is not found
// Because it may not be present for existing configs.
func GeCustomFieldTypeAnnotation(annotations []*anypb.Any) string {
	cf := &pbjira.CustomField{}
	for _, v := range annotations {
		if v.MessageIs(cf) {
			err := v.UnmarshalTo(cf)
			if err != nil {
				return ""
			}
			return cf.GetType()
		}
	}
	return ""
}

func GetProjectAnnotation(annotations []*anypb.Any) *pbjira.JCIssueTypeProject {
	pta := &pbjira.JCIssueTypeProject{}
	for _, a := range annotations {
		if a.MessageIs(pta) {
			err := a.UnmarshalTo(pta)
			if err != nil {
				return nil
			}
			return pta
		}
	}
	return nil
}

func findIssueTypeFromProject(project *jira.Project, issueTypeId string) *jira.IssueType {
	for _, issueType := range project.IssueTypes {
		if issueType.ID == issueTypeId {
			return &issueType
		}
	}
	return nil
}
