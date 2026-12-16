package prs

import (
	"sort"
	"time"

	"github.com/georgearnall/gh-monitor/internal/ghclient"
)

type PR struct {
	Repo           string    `json:"repo"`
	Number         int       `json:"number"`
	Title          string    `json:"title"`
	HeadBranch     string    `json:"head_branch"`
	URL            string    `json:"url"`
	UpdatedAt      time.Time `json:"updated_at"`
	State          string    `json:"state"` // SUCCESS|FAILURE|ERROR|PENDING|EXPECTED|""
	Passing        int       `json:"passing"`
	Failing        int       `json:"failing"`
	Pending        int       `json:"pending"`
	Total          int       `json:"total"`
	ReviewDecision string    `json:"review_decision"` // APPROVED|CHANGES_REQUESTED|REVIEW_REQUIRED|""
	ReviewCount    int       `json:"review_count"`
	CommentCount   int       `json:"comment_count"`
}

// IsFailing reports whether any check in the rollup is in a failure state.
func (p PR) IsFailing() bool {
	switch p.State {
	case "FAILURE", "ERROR":
		return true
	}
	return false
}

// IsPending reports whether any check is still running.
func (p PR) IsPending() bool {
	switch p.State {
	case "PENDING", "EXPECTED":
		return true
	}
	return false
}

// IsPassing reports whether all checks (if any) succeeded.
func (p PR) IsPassing() bool {
	return p.State == "SUCCESS"
}

const query = `
{
  viewer {
    pullRequests(states: OPEN, first: 50, orderBy: {field: UPDATED_AT, direction: DESC}) {
      nodes {
        number
        title
        url
        isDraft
        updatedAt
        headRefName
        reviewDecision
        reviews(first: 1) { totalCount }
        comments(first: 1) { totalCount }
        repository { nameWithOwner }
        commits(last: 1) {
          nodes {
            commit {
              statusCheckRollup {
                state
                contexts(first: 100) {
                  totalCount
                  nodes {
                    __typename
                    ... on CheckRun { conclusion status }
                    ... on StatusContext { state }
                  }
                }
              }
            }
          }
        }
      }
    }
  }
  assignedPRs: search(query: "is:pr is:open assignee:@me -author:@me", type: ISSUE, first: 50) {
    nodes {
      ... on PullRequest {
        number
        title
        url
        isDraft
        updatedAt
        headRefName
        reviewDecision
        reviews(first: 1) { totalCount }
        comments(first: 1) { totalCount }
        repository { nameWithOwner }
        commits(last: 1) {
          nodes {
            commit {
              statusCheckRollup {
                state
                contexts(first: 100) {
                  totalCount
                  nodes {
                    __typename
                    ... on CheckRun { conclusion status }
                    ... on StatusContext { state }
                  }
                }
              }
            }
          }
        }
      }
    }
  }
}`

type response struct {
	Viewer struct {
		PullRequests struct {
			Nodes []prNode `json:"nodes"`
		} `json:"pullRequests"`
	} `json:"viewer"`
	AssignedPRs struct {
		Nodes []prNode `json:"nodes"`
	} `json:"assignedPRs"`
}

type prNode struct {
	Number         int       `json:"number"`
	Title          string    `json:"title"`
	URL            string    `json:"url"`
	IsDraft        bool      `json:"isDraft"`
	UpdatedAt      time.Time `json:"updatedAt"`
	HeadRefName    string    `json:"headRefName"`
	ReviewDecision string    `json:"reviewDecision"`
	Reviews        struct {
		TotalCount int `json:"totalCount"`
	} `json:"reviews"`
	Comments struct {
		TotalCount int `json:"totalCount"`
	} `json:"comments"`
	Repository struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup *struct {
					State    string `json:"state"`
					Contexts struct {
						TotalCount int           `json:"totalCount"`
						Nodes      []contextNode `json:"nodes"`
					} `json:"contexts"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

type contextNode struct {
	Typename string `json:"__typename"`
	// CheckRun fields
	Conclusion string `json:"conclusion,omitempty"`
	Status     string `json:"status,omitempty"`
	// StatusContext field
	State string `json:"state,omitempty"`
}

// Poll returns the authenticated user's open, non-draft pull requests with
// aggregated status-check counts. The first slice is PRs authored by the
// viewer; the second is PRs assigned to the viewer by others.
// PRs whose UpdatedAt is before `since` are dropped; a zero `since` disables
// the filter and returns everything.
//
// Partial results are kept: viewer.pullRequests spans every org the user
// belongs to, and PRs in a SAML-protected org the token isn't authorised
// for come back as null nodes plus a FORBIDDEN error. Those nodes are
// skipped rather than failing the whole poll.
func Poll(client *ghclient.Client, since time.Time) (authored []PR, assigned []PR, err error) {
	var resp response
	if err := client.GraphQLBestEffort(query, nil, &resp); err != nil {
		return nil, nil, err
	}
	authored = parseNodes(resp.Viewer.PullRequests.Nodes, since)
	assigned = parseNodes(resp.AssignedPRs.Nodes, since)
	prSort(authored)
	prSort(assigned)
	return authored, assigned, nil
}

func parseNodes(nodes []prNode, since time.Time) []PR {
	out := make([]PR, 0, len(nodes))
	for _, n := range nodes {
		if n.IsDraft || n.Number == 0 {
			continue
		}
		if !since.IsZero() && n.UpdatedAt.Before(since) {
			continue
		}
		pr := PR{
			Repo:           n.Repository.NameWithOwner,
			Number:         n.Number,
			Title:          n.Title,
			HeadBranch:     n.HeadRefName,
			URL:            n.URL,
			UpdatedAt:      n.UpdatedAt,
			ReviewDecision: n.ReviewDecision,
			ReviewCount:    n.Reviews.TotalCount,
			CommentCount:   n.Comments.TotalCount,
		}
		if len(n.Commits.Nodes) > 0 {
			if r := n.Commits.Nodes[0].Commit.StatusCheckRollup; r != nil {
				pr.State = r.State
				pr.Total = r.Contexts.TotalCount
				for _, ctx := range r.Contexts.Nodes {
					bucket(ctx, &pr)
				}
			}
		}
		out = append(out, pr)
	}
	return out
}

func prSort(ps []PR) {
	sort.Slice(ps, func(i, j int) bool {
		if ps[i].IsFailing() != ps[j].IsFailing() {
			return ps[i].IsFailing()
		}
		if ps[i].IsPending() != ps[j].IsPending() {
			return ps[i].IsPending()
		}
		return ps[i].UpdatedAt.After(ps[j].UpdatedAt)
	})
}

func bucket(c contextNode, pr *PR) {
	switch c.Typename {
	case "CheckRun":
		if c.Status != "COMPLETED" {
			pr.Pending++
			return
		}
		switch c.Conclusion {
		case "SUCCESS":
			pr.Passing++
		case "FAILURE", "TIMED_OUT", "STARTUP_FAILURE", "CANCELLED":
			pr.Failing++
		default:
			// NEUTRAL, SKIPPED, STALE — count as passing for rollup purposes,
			// since they don't block a merge.
			pr.Passing++
		}
	case "StatusContext":
		switch c.State {
		case "SUCCESS":
			pr.Passing++
		case "FAILURE", "ERROR":
			pr.Failing++
		case "PENDING", "EXPECTED":
			pr.Pending++
		}
	}
}
