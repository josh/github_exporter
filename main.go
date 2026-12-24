package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/alexflint/go-arg"
	"github.com/google/go-github/v93/github"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/client_golang/prometheus/push"
	"github.com/prometheus/common/expfmt"
	"golang.org/x/oauth2"
	"golang.org/x/sync/errgroup"
)

// constants settable at build time
var (
	Version = "1.4.8"
)

var (
	registry = prometheus.NewRegistry()

	repoCount = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "github_repo_count",
			Help: "The total number of repositories",
		},
		[]string{"owner", "visibility", "archived"},
	)

	issueCount          *prometheus.GaugeVec
	issueCountHasAuthor bool

	notificationCount = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "github_notification_count",
			Help: "The number of notifications",
		},
		[]string{"unread"},
	)

	workflowRunNumber = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "github_workflow_run_number",
			Help: "The latest run number for a workflow.",
		},
		[]string{"github_repo", "workflow_name"},
	)

	workflowRunState = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "github_workflow_run_conclusion",
			Help: "The latest state of a workflow run.",
		},
		[]string{"github_repo", "workflow_name", "github_workflow_run_conclusion"},
	)

	lastSuccess = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "github_exporter_last_success_timestamp_seconds",
			Help: "Unix time of the last successful update for each metrics source.",
		},
		[]string{"source"},
	)

	updateErrors = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "github_exporter_errors_total",
			Help: "The number of failed updates for each metrics source.",
		},
		[]string{"source"},
	)

	rateLimitLimit = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "github_rate_limit_limit",
			Help: "The GitHub API request limit from the most recent response.",
		},
		[]string{"resource"},
	)

	rateLimitRemaining = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "github_rate_limit_remaining",
			Help: "The GitHub API requests remaining from the most recent response.",
		},
		[]string{"resource"},
	)

	rateLimitReset = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "github_rate_limit_reset_timestamp_seconds",
			Help: "Unix time when the GitHub API rate limit window resets.",
		},
		[]string{"resource"},
	)
)

func init() {
	registry.MustRegister(repoCount, notificationCount, workflowRunNumber, workflowRunState,
		lastSuccess, updateErrors, rateLimitLimit, rateLimitRemaining, rateLimitReset)

	for _, source := range []string{"notifications", "issues", "workflows"} {
		updateErrors.WithLabelValues(source)
	}
}

type generateCommand struct {
	Output             string  `arg:"-o,--output,env:GITHUB_EXPORTER_OUTPUT" placeholder:"FILE"`
	PushgatewayURL     url.URL `arg:"-p,--pushgateway-url,env:GITHUB_EXPORTER_PUSHGATEWAY_URL" placeholder:"URL"`
	PushgatewayRetries int     `arg:"-r,--pushgateway-retries,env:GITHUB_EXPORTER_PUSHGATEWAY_RETRIES" default:"1" placeholder:"RETRIES"`
}

type serveCommand struct {
	Addr     string        `arg:"-l,--listen,env:GITHUB_EXPORTER_LISTEN" default:":9448" placeholder:"ADDRESS:PORT"`
	Interval time.Duration `arg:"-i,--interval,env:GITHUB_EXPORTER_INTERVAL" default:"15m" placeholder:"INTERVAL"`
}

type mainCommand struct {
	Token    string           `arg:"-t,--token,env:GITHUB_TOKEN" placeholder:"TOKEN"`
	Authors  string           `arg:"--authors,env:GITHUB_EXPORTER_AUTHORS" placeholder:"AUTHORS" help:"Break out open issue and pull request counts for these comma separated authors"`
	Verbose  bool             `arg:"-v,--verbose,env:GITHUB_EXPORTER_VERBOSE" help:"Enable verbose logging"`
	Version  bool             `arg:"-V,--version" help:"Print version information"`
	Generate *generateCommand `arg:"subcommand:generate"`
	Serve    *serveCommand    `arg:"subcommand:serve"`
}

func main() {
	var args mainCommand
	p := arg.MustParse(&args)

	if args.Version {
		fmt.Println(Version)
		os.Exit(0)
	}

	if args.Token == "" {
		args.Token = fetchGitHubToken()
	}

	if args.Token == "" {
		p.WriteUsage(os.Stderr)
		fmt.Fprintln(os.Stderr, "error: --token is required (or environment variable GITHUB_TOKEN)")
		os.Exit(1)
	}

	warnIfIncompatibleToken(args.Token)

	ctx := context.Background()

	ts := oauth2.StaticTokenSource(
		&oauth2.Token{AccessToken: args.Token},
	)
	httpClient := oauth2.NewClient(ctx, ts)
	httpClient.Transport = &rateLimitRoundTripper{wrapped: httpClient.Transport}
	if args.Verbose {
		httpClient.Transport = &loggingRoundTripper{wrapped: httpClient.Transport}
	}
	client, err := github.NewClient(github.WithHTTPClient(httpClient))
	if err != nil {
		log.Fatalf("Error creating GitHub client: %v", err)
	}

	authors := parseAuthors(args.Authors)
	registerIssueCount(len(authors) > 0)

	switch {
	case args.Generate != nil:
		if err := updateGitHubMetrics(client, ctx, authors, workflowRunTracker{}); err != nil {
			log.Fatalf("Error fetching metrics: %v", err)
		}

		// If no output or pushgateway is specified, write to stdout
		if args.Generate.Output == "" && args.Generate.PushgatewayURL.String() == "" {
			args.Generate.Output = "-"
		}

		if args.Generate.Output == "-" {
			if err := writeToStdout(registry); err != nil {
				log.Fatalf("Error writing metrics: %v", err)
			}
		} else if args.Generate.Output != "" {
			if err := prometheus.WriteToTextfile(args.Generate.Output, registry); err != nil {
				log.Fatalf("Error writing metrics: %v", err)
			}
		}

		if args.Generate.PushgatewayURL.String() != "" {
			pushHTTPClient := http.DefaultClient
			pusher := push.New(args.Generate.PushgatewayURL.String(), "github").Client(pushHTTPClient).Gatherer(registry)
			var err error
			for i := 1; i < args.Generate.PushgatewayRetries; i++ {
				if err = pusher.Push(); err == nil {
					break
				}
				log.Printf("Error pushing metrics, retrying (%d/%d): %v", i, args.Generate.PushgatewayRetries, err)
				time.Sleep(2 * time.Second)
			}
			if err != nil {
				log.Fatalf("Error pushing metrics after %d retries: %v", args.Generate.PushgatewayRetries, err)
			}
		}

	case args.Serve != nil:
		registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

		tracker := workflowRunTracker{}
		go func() {
			log.Printf("[%s] Updating GitHub metrics", time.Now().Format(time.RFC3339))
			if err := updateGitHubMetrics(client, ctx, authors, tracker); err != nil {
				log.Printf("[%s] Error fetching metrics: %v", time.Now().Format(time.RFC3339), err)
			}

			for range time.Tick(args.Serve.Interval) {
				log.Printf("[%s] Updating GitHub metrics", time.Now().Format(time.RFC3339))
				if err := updateGitHubMetrics(client, ctx, authors, tracker); err != nil {
					log.Printf("[%s] Error fetching GitHub metrics: %v", time.Now().Format(time.RFC3339), err)
				}
			}
		}()

		var ln net.Listener
		var err error
		if os.Getenv("LISTEN_FDS") == "1" {
			ln, err = activationListener()
		} else {
			ln, err = net.Listen("tcp", args.Serve.Addr)
		}
		if err != nil {
			log.Fatalf("Error listening on %s: %v", args.Serve.Addr, err)
		}
		defer func() {
			if err := ln.Close(); err != nil {
				log.Printf("Error closing listener: %v", err)
			}
		}()

		http.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{Registry: registry}))
		log.Fatal(http.Serve(ln, nil))

	default:
		p.WriteHelp(os.Stdout)
		os.Exit(1)
	}
}

func warnIfIncompatibleToken(token string) {
	switch {
	case strings.HasPrefix(token, "github_pat_"):
		log.Println("Warning: fine-grained personal access tokens do not support the notifications API; notification metrics will fail")
	case strings.HasPrefix(token, "ghs_"):
		log.Println("Warning: GitHub App installation tokens do not support user-scoped APIs; notifications, issue, and repository metrics will fail")
	case strings.HasPrefix(token, "ghu_"):
		log.Println("Warning: GitHub App user-to-server tokens do not support the notifications API; notification metrics will fail")
	}
}

type loggingRoundTripper struct {
	wrapped http.RoundTripper
}

func (l loggingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	fmt.Fprintf(os.Stderr, "[%s] %s %s\n", time.Now().Format(time.RFC3339), req.Method, req.URL)
	return l.wrapped.RoundTrip(req)
}

type rateLimitRoundTripper struct {
	wrapped http.RoundTripper
}

func (r rateLimitRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.wrapped.RoundTrip(req)
	if err != nil {
		return resp, err
	}

	resource := resp.Header.Get("X-RateLimit-Resource")
	if resource == "" {
		return resp, nil
	}

	for header, gauge := range map[string]*prometheus.GaugeVec{
		"X-RateLimit-Limit":     rateLimitLimit,
		"X-RateLimit-Remaining": rateLimitRemaining,
		"X-RateLimit-Reset":     rateLimitReset,
	} {
		if value, err := strconv.ParseFloat(resp.Header.Get(header), 64); err == nil {
			gauge.WithLabelValues(resource).Set(value)
		}
	}

	return resp, nil
}

func fetchGitHubToken() string {
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		return token
	}
	if token := os.Getenv("GH_TOKEN"); token != "" {
		return token
	}

	if credsDir := os.Getenv("CREDENTIALS_DIRECTORY"); credsDir != "" {
		filenames := []string{"GITHUB_TOKEN", "GH_TOKEN", "github-token", "gh-token"}
		for _, filename := range filenames {
			filepath := credsDir + "/" + filename
			if data, err := os.ReadFile(filepath); err == nil {
				token := string(bytes.TrimSpace(data))
				if token != "" {
					return token
				}
			}
		}
	}

	return ""
}

func updateGitHubMetrics(client *github.Client, ctx context.Context, authors []string, tracker workflowRunTracker) error {
	var g errgroup.Group

	g.Go(trackSource("notifications", func() error {
		if err := updateNotificationsMetrics(ctx, client); err != nil {
			return fmt.Errorf("notifications metrics: %w", err)
		}
		return nil
	}))

	g.Go(trackSource("issues", func() error {
		if err := updateIssueMetrics(ctx, client, authors); err != nil {
			return fmt.Errorf("issue metrics: %w", err)
		}
		return nil
	}))

	g.Go(trackSource("workflows", func() error {
		repos, err := fetchUserRepos(ctx, client)
		if err != nil {
			return fmt.Errorf("fetching repos: %w", err)
		}

		if err := updateRepoCountMetrics(ctx, repos); err != nil {
			return fmt.Errorf("repo count metrics: %w", err)
		}

		return tracker.update(ctx, client, repos)
	}))

	return g.Wait()
}

func trackSource(source string, update func() error) func() error {
	return func() error {
		if err := update(); err != nil {
			updateErrors.WithLabelValues(source).Inc()
			return err
		}
		lastSuccess.WithLabelValues(source).SetToCurrentTime()
		return nil
	}
}

const issuesGraphQLQuery = `
query($login: String!) {
	user(login: $login) {
		repositories(first: 100, affiliations: OWNER, isArchived: false) {
			nodes {
				nameWithOwner
				openIssues: issues(states: OPEN) { totalCount }
				closedIssues: issues(states: CLOSED) { totalCount }
				openPulls: pullRequests(states: OPEN) { totalCount }
				closedPulls: pullRequests(states: CLOSED) { totalCount }
			}
		}
	}
}`

type graphQLIssuesResponse struct {
	Data struct {
		User struct {
			Repositories struct {
				Nodes []struct {
					NameWithOwner string `json:"nameWithOwner"`
					OpenIssues    struct {
						TotalCount int `json:"totalCount"`
					} `json:"openIssues"`
					ClosedIssues struct {
						TotalCount int `json:"totalCount"`
					} `json:"closedIssues"`
					OpenPulls struct {
						TotalCount int `json:"totalCount"`
					} `json:"openPulls"`
					ClosedPulls struct {
						TotalCount int `json:"totalCount"`
					} `json:"closedPulls"`
				} `json:"nodes"`
			} `json:"repositories"`
		} `json:"user"`
	} `json:"data"`
}

const openItemsGraphQLQuery = `
query($q: String!, $after: String) {
	search(query: $q, type: ISSUE, first: 100, after: $after) {
		pageInfo {
			hasNextPage
			endCursor
		}
		nodes {
			__typename
			... on Issue {
				repository { nameWithOwner }
				author { login __typename }
			}
			... on PullRequest {
				repository { nameWithOwner }
				author { login __typename }
			}
		}
	}
}`

type graphQLOpenItemsResponse struct {
	Data struct {
		Search struct {
			PageInfo struct {
				HasNextPage bool   `json:"hasNextPage"`
				EndCursor   string `json:"endCursor"`
			} `json:"pageInfo"`
			Nodes []struct {
				Typename   string `json:"__typename"`
				Repository struct {
					NameWithOwner string `json:"nameWithOwner"`
				} `json:"repository"`
				Author struct {
					Login    string `json:"login"`
					Typename string `json:"__typename"`
				} `json:"author"`
			} `json:"nodes"`
		} `json:"search"`
	} `json:"data"`
}

type repoIssueType struct {
	repo      string
	issueType string
}

func writeToStdout(reg *prometheus.Registry) error {
	enc := expfmt.NewEncoder(os.Stdout, expfmt.NewFormat(expfmt.TypeTextPlain))
	mfs, err := reg.Gather()
	if err != nil {
		return err
	}
	for _, mf := range mfs {
		if err := enc.Encode(mf); err != nil {
			return err
		}
	}
	return nil
}

func activationListener() (net.Listener, error) {
	if os.Getenv("LISTEN_PID") != fmt.Sprintf("%d", os.Getpid()) {
		return nil, fmt.Errorf("expected LISTEN_PID=%d, but was %s", os.Getpid(), os.Getenv("LISTEN_PID"))
	}

	if os.Getenv("LISTEN_FDS") != "1" {
		return nil, fmt.Errorf("expected LISTEN_FDS=1, but was %s", os.Getenv("LISTEN_FDS"))
	}

	names := strings.Split(os.Getenv("LISTEN_FDNAMES"), ":")
	if len(names) != 1 {
		return nil, fmt.Errorf("expected LISTEN_FDNAMES to set 1 name, but was '%s'", os.Getenv("LISTEN_FDNAMES"))
	}

	fd := 3
	syscall.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), names[0])

	ln, err := net.FileListener(f)
	if err != nil {
		return nil, err
	}

	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("failed to close file: %w", err)
	}

	return ln, nil
}

func updateNotificationsMetrics(ctx context.Context, client *github.Client) error {
	notifications, _, err := client.Activity.ListNotifications(ctx, nil)
	if err != nil {
		return err
	}

	unreadCount := 0
	for _, notification := range notifications {
		if notification.Unread != nil && *notification.Unread {
			unreadCount++
		}
	}
	notificationCount.With(prometheus.Labels{"unread": "true"}).Set(float64(unreadCount))

	return nil
}

func updateIssueMetrics(ctx context.Context, client *github.Client, authors []string) error {
	user, _, err := client.Users.Get(ctx, "")
	if err != nil {
		return err
	}
	username := user.GetLogin()

	variables := map[string]any{
		"login": username,
	}

	var response graphQLIssuesResponse
	if err := executeGraphQL(client, ctx, issuesGraphQLQuery, variables, &response); err != nil {
		return err
	}

	repos := response.Data.User.Repositories.Nodes

	var openByAuthor map[repoIssueType]map[string]int
	if len(authors) > 0 {
		known := make(map[string]bool, len(repos))
		for _, repo := range repos {
			known[repo.NameWithOwner] = true
		}

		openByAuthor, err = fetchOpenCountsByAuthor(ctx, client, username, authors, known)
		if err != nil {
			return err
		}
	}

	issueCount.DeletePartialMatch(prometheus.Labels{"state": "open"})

	for _, repo := range repos {
		setIssueCounts(repo.NameWithOwner, "issue",
			repo.OpenIssues.TotalCount, repo.ClosedIssues.TotalCount,
			openByAuthor[repoIssueType{repo.NameWithOwner, "issue"}])

		setIssueCounts(repo.NameWithOwner, "pull",
			repo.OpenPulls.TotalCount, repo.ClosedPulls.TotalCount,
			openByAuthor[repoIssueType{repo.NameWithOwner, "pull"}])
	}

	return nil
}

func registerIssueCount(withAuthor bool) {
	issueCountHasAuthor = withAuthor

	labels := []string{"github_repo", "type", "state"}
	if withAuthor {
		labels = append(labels, "author")
	}

	issueCount = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "github_issue_count",
			Help: "The count of issues or pulls",
		},
		labels,
	)
	registry.MustRegister(issueCount)
}

func setIssueCount(repo string, issueType string, state string, author string, count int) {
	labels := prometheus.Labels{
		"github_repo": repo,
		"type":        issueType,
		"state":       state,
	}
	if issueCountHasAuthor {
		labels["author"] = author
	}

	issueCount.With(labels).Set(float64(count))
}

func setIssueCounts(repo string, issueType string, open int, closed int, openByAuthor map[string]int) {
	tracked := 0
	for author, count := range openByAuthor {
		setIssueCount(repo, issueType, "open", author, count)
		tracked += count
	}

	setIssueCount(repo, issueType, "open", "", max(open-tracked, 0))
	setIssueCount(repo, issueType, "closed", "", closed)
}

func fetchOpenCountsByAuthor(ctx context.Context, client *github.Client, username string, authors []string, known map[string]bool) (map[repoIssueType]map[string]int, error) {
	allowed := allowedAuthors(authors, username)
	counts := map[repoIssueType]map[string]int{}

	variables := map[string]any{
		"q": "is:open archived:false user:" + username,
	}

	for {
		var response graphQLOpenItemsResponse
		if err := executeGraphQL(client, ctx, openItemsGraphQLQuery, variables, &response); err != nil {
			return nil, err
		}

		for _, node := range response.Data.Search.Nodes {
			var issueType string
			switch node.Typename {
			case "Issue":
				issueType = "issue"
			case "PullRequest":
				issueType = "pull"
			default:
				continue
			}

			if !known[node.Repository.NameWithOwner] {
				continue
			}

			author := normalizeAuthor(node.Author.Login, node.Author.Typename)
			if author == "" || !allowed[strings.ToLower(author)] {
				continue
			}

			key := repoIssueType{node.Repository.NameWithOwner, issueType}
			if counts[key] == nil {
				counts[key] = map[string]int{}
			}
			counts[key][author]++
		}

		pageInfo := response.Data.Search.PageInfo
		if !pageInfo.HasNextPage || pageInfo.EndCursor == "" {
			return counts, nil
		}
		variables["after"] = pageInfo.EndCursor
	}
}

func parseAuthors(value string) []string {
	var authors []string
	for _, author := range strings.Split(value, ",") {
		if author = strings.TrimSpace(author); author != "" {
			authors = append(authors, author)
		}
	}
	return authors
}

func allowedAuthors(authors []string, username string) map[string]bool {
	allowed := make(map[string]bool, len(authors))
	for _, author := range authors {
		author = strings.TrimPrefix(author, "@")
		if strings.EqualFold(author, "me") {
			author = username
		}
		allowed[strings.ToLower(author)] = true
	}
	return allowed
}

func normalizeAuthor(login string, typename string) string {
	if login == "" {
		return ""
	}
	if typename == "Bot" {
		return "app/" + login
	}
	return login
}

func fetchUserRepos(ctx context.Context, client *github.Client) ([]*github.Repository, error) {
	opts := &github.RepositoryListByAuthenticatedUserOptions{
		Type:      "owner",
		Sort:      "full_name",
		Direction: "asc",
		ListOptions: github.ListOptions{
			PerPage: 100,
		},
	}

	var allRepos []*github.Repository
	for {
		repos, resp, err := client.Repositories.ListByAuthenticatedUser(ctx, opts)
		if err != nil {
			return nil, err
		}

		for _, repo := range repos {
			if repo != nil {
				allRepos = append(allRepos, repo)
			}
		}

		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	return allRepos, nil
}

func updateRepoCountMetrics(ctx context.Context, repos []*github.Repository) error {
	repoCounts := make(map[string]map[string]map[string]int)

	for _, repo := range repos {
		owner := repo.GetOwner().GetLogin()

		visibility := "public"
		if repo.GetPrivate() {
			visibility = "private"
		}

		archived := "false"
		if repo.GetArchived() {
			archived = "true"
		}

		if repoCounts[owner] == nil {
			repoCounts[owner] = make(map[string]map[string]int)
		}
		if repoCounts[owner][visibility] == nil {
			repoCounts[owner][visibility] = make(map[string]int)
		}

		repoCounts[owner][visibility][archived]++
	}

	for owner, visCounts := range repoCounts {
		for visibility, archCounts := range visCounts {
			for archived, count := range archCounts {
				repoCount.With(prometheus.Labels{
					"owner":      owner,
					"visibility": visibility,
					"archived":   archived,
				}).Set(float64(count))
			}
		}
	}

	return nil
}

type graphQLRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

var workflowConclusions = []string{"action_required", "cancelled", "failure", "neutral",
	"skipped", "stale", "startup_failure", "success", "timed_out"}

type repoState struct {
	fullName string
	branch   string
	known    map[int64]*github.WorkflowRun
	names    map[string]bool
}

func deleteWorkflowSeries(labels prometheus.Labels) {
	workflowRunNumber.DeletePartialMatch(labels)
	workflowRunState.DeletePartialMatch(labels)
}

// workflowRunTracker remembers the newest run seen per workflow so a stale
// runs listing can never move a reported outcome backwards.
type workflowRunTracker map[int64]*repoState

func (t workflowRunTracker) update(ctx context.Context, client *github.Client, repos []*github.Repository) error {
	var g errgroup.Group

	active := make(map[int64]bool, len(repos))
	for _, repo := range repos {
		if !repo.GetArchived() {
			active[repo.GetID()] = true
		}
	}
	for id, s := range t {
		if !active[id] {
			deleteWorkflowSeries(prometheus.Labels{"github_repo": s.fullName})
			delete(t, id)
		}
	}

	for _, repo := range repos {
		if !active[repo.GetID()] {
			continue
		}
		s := t[repo.GetID()]
		if s == nil {
			s = &repoState{fullName: repo.GetFullName(), known: map[int64]*github.WorkflowRun{}}
			t[repo.GetID()] = s
		}
		g.Go(func() error {
			if err := s.update(ctx, client, repo); err != nil {
				return fmt.Errorf("workflow metrics for %s: %w", repo.GetFullName(), err)
			}
			return nil
		})
	}

	return g.Wait()
}

func (s *repoState) update(ctx context.Context, client *github.Client, repo *github.Repository) error {
	owner, repoName := repo.GetOwner().GetLogin(), repo.GetName()
	fullName, branch := repo.GetFullName(), repo.GetDefaultBranch()

	if s.fullName != fullName || (s.branch != "" && s.branch != branch) {
		deleteWorkflowSeries(prometheus.Labels{"github_repo": s.fullName})
		s.known = map[int64]*github.WorkflowRun{}
		s.names = nil
	}
	s.fullName, s.branch = fullName, branch

	// Filtering by status server-side returned staler listings than filtering here.
	runs, _, err := client.Actions.ListRepositoryWorkflowRuns(ctx, owner, repoName, &github.ListWorkflowRunsOptions{
		Branch: branch,
		ListOptions: github.ListOptions{
			PerPage: 100,
		},
	})
	if err != nil {
		return err
	}

	for _, run := range runs.WorkflowRuns {
		if run.GetStatus() != "completed" {
			continue
		}
		// Reruns keep their run number and bump the attempt.
		id := run.GetWorkflowID()
		if cur, ok := s.known[id]; !ok || run.GetRunNumber() > cur.GetRunNumber() ||
			(run.GetRunNumber() == cur.GetRunNumber() && run.GetRunAttempt() > cur.GetRunAttempt()) {
			s.known[id] = run
		}
	}

	workflows, _, err := client.Actions.ListWorkflows(ctx, owner, repoName, &github.ListOptions{PerPage: 100})
	if err != nil {
		return err
	}

	listed := make(map[int64]bool, len(workflows.Workflows))
	names := map[string]bool{}
	for _, workflow := range workflows.Workflows {
		listed[workflow.GetID()] = true
		latestRun, ok := s.known[workflow.GetID()]
		if !ok {
			continue
		}
		names[workflow.GetName()] = true
		workflowRunNumber.With(prometheus.Labels{
			"github_repo":   fullName,
			"workflow_name": workflow.GetName(),
		}).Set(float64(latestRun.GetRunNumber()))

		for _, conclusion := range workflowConclusions {
			value := 0.0
			if conclusion == latestRun.GetConclusion() {
				value = 1.0
			}
			workflowRunState.With(prometheus.Labels{
				"github_repo":                    fullName,
				"workflow_name":                  workflow.GetName(),
				"github_workflow_run_conclusion": conclusion,
			}).Set(value)
		}
	}

	for id := range s.known {
		if !listed[id] {
			delete(s.known, id)
		}
	}
	for name := range s.names {
		if !names[name] {
			deleteWorkflowSeries(prometheus.Labels{"github_repo": fullName, "workflow_name": name})
		}
	}
	s.names = names
	return nil
}

func executeGraphQL(client *github.Client, ctx context.Context, query string, variables map[string]any, response any) error {
	req := graphQLRequest{
		Query:     query,
		Variables: variables,
	}

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(req); err != nil {
		return err
	}

	graphqlReq, err := http.NewRequestWithContext(ctx, "POST", "https://api.github.com/graphql", &buf)
	if err != nil {
		return err
	}

	resp, err := client.Client().Do(graphqlReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("graphql request failed: %s", resp.Status)
	}

	return json.NewDecoder(resp.Body).Decode(response)
}
