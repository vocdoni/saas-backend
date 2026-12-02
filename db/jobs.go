package db

import (
	"context"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/vocdoni/saas-backend/internal"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// SetJob creates a new job record in the database or updates an existing one.
func (ms *MongoStorage) SetJob(job *Job) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()

	// If no ID is set, create a new one
	if job.ID == bson.NilObjectID {
		job.ID = bson.NewObjectID()
	}

	// Create update document
	updateDoc, err := dynamicUpdateDocument(job, nil)
	if err != nil {
		return fmt.Errorf("failed to create update document: %w", err)
	}

	// Upsert the job
	filter := bson.M{"jobId": job.JobID}
	opts := options.UpdateOne().SetUpsert(true)
	_, err = ms.jobs.UpdateOne(ctx, filter, updateDoc, opts)
	if err != nil {
		return fmt.Errorf("failed to upsert job: %w", err)
	}

	return nil
}

// Job retrieves a job by its jobId.
func (ms *MongoStorage) Job(jobID string) (*Job, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	var job Job
	filter := bson.M{"jobId": jobID}
	err := ms.jobs.FindOne(ctx, filter).Decode(&job)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to get job: %w", err)
	}

	return &job, nil
}

// CreateJob creates a new job record with initial data.
func (ms *MongoStorage) CreateJob(jobID string, jobType JobType, orgAddress common.Address, total int) error {
	job := &Job{
		JobID:      jobID,
		Type:       jobType,
		OrgAddress: orgAddress,
		Total:      total,
		Added:      0,
		Errors:     []string{},
		CreatedAt:  time.Now(),
	}

	return ms.SetJob(job)
}

// CreateTxJob inserts a new transaction job in the pending state. Unlike CreateJob
// (import jobs), it carries no Total/Added counters; the outcome is recorded later
// via SetJobStatus.
func (ms *MongoStorage) CreateTxJob(jobID string, jobType JobType, orgAddress common.Address) error {
	return ms.CreateTxJobWithResult(jobID, jobType, orgAddress, nil)
}

// CreateTxJobWithResult is CreateTxJob seeding the job with an already-known partial
// result. A vote relay uses it to record the process id and the nullifier it derived
// from the signed envelope, so both are readable while the job is still pending and
// after it failed — SetJobStatus only overwrites `result` when it is handed a non-nil
// one, so the seeded fields survive the terminal write.
func (ms *MongoStorage) CreateTxJobWithResult(
	jobID string, jobType JobType, orgAddress common.Address, result *JobResult,
) error {
	now := time.Now()
	return ms.SetJob(&Job{
		JobID:       jobID,
		Type:        jobType,
		OrgAddress:  orgAddress,
		Errors:      []string{},
		Status:      JobStatusPending,
		Result:      result,
		CreatedAt:   now,
		Instance:    ms.instanceID,
		HeartbeatAt: now,
	})
}

// CreateVoteBatchJob inserts the single pending job that covers a whole POST /votes
// batch. votes is index-aligned with the request and already carries each envelope's
// process id and nullifier; Total is the batch size, so job progress is the number of
// envelopes that have reported an outcome.
func (ms *MongoStorage) CreateVoteBatchJob(jobID string, orgAddress common.Address, votes []VoteJobResult) error {
	now := time.Now()
	return ms.SetJob(&Job{
		JobID:       jobID,
		Type:        JobTypeRelayVotes,
		OrgAddress:  orgAddress,
		Total:       len(votes),
		Errors:      []string{},
		Status:      JobStatusPending,
		Result:      &JobResult{Votes: votes},
		CreatedAt:   now,
		Instance:    ms.instanceID,
		HeartbeatAt: now,
	})
}

// TerminalVoteBatchStatus derives the outcome of a batch vote job from its per-envelope entries:
// completed only when every envelope was, failed otherwise, with one error line per failure.
//
// It is exported because two paths must agree on it — the worker that closes the job once the last
// envelope reports, and the read path, which derives the same answer when it finds a job with every
// envelope reported but no terminal status stored (a crash between those two writes, or simply a
// read landing in the moment between them). Sharing the function is what keeps the stored and the
// derived status from ever disagreeing.
func TerminalVoteBatchStatus(votes []VoteJobResult) (JobStatus, []string) {
	status, errs := JobStatusCompleted, []string{}
	for i, vote := range votes {
		if vote.Status != JobStatusCompleted {
			status = JobStatusFailed
			errs = append(errs, fmt.Sprintf("vote %d: %s", i, vote.Error))
		}
	}
	return status, errs
}

// RecordBatchVoteOutcome records the terminal outcome of one envelope of a batch vote
// job: pass the chain-returned voteID and an empty errMsg on success, or a nil voteID
// and the failure reason. Workers run concurrently, so the per-envelope write and the
// progress counter are applied in a single atomic update; the worker that completes the
// last envelope is the one that closes the job, marking it completed when every envelope
// succeeded and failed otherwise.
func (ms *MongoStorage) RecordBatchVoteOutcome(jobID string, index int, voteID internal.HexBytes, errMsg string) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()

	status := JobStatusCompleted
	if errMsg != "" {
		status = JobStatusFailed
	}
	item := fmt.Sprintf("result.votes.%d.", index)
	set := bson.M{item + "status": status}
	if len(voteID) > 0 {
		set[item+"voteID"] = voteID
	}
	if errMsg != "" {
		set[item+"error"] = errMsg
	}

	// require the entry to already exist: a $set on an out-of-range array index would pad the array
	// with nulls up to it, and the $inc would count an envelope that is not part of the batch and
	// close the job early. Matching on $exists makes an out-of-range write a no-op instead.
	var job Job
	err := ms.jobs.FindOneAndUpdate(ctx,
		bson.M{"jobId": jobID, fmt.Sprintf("result.votes.%d", index): bson.M{"$exists": true}},
		bson.M{"$set": set, "$inc": bson.M{"added": 1}},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&job)
	if err != nil {
		if err == mongo.ErrNoDocuments {
			// tell a missing job apart from a bad index, so an out-of-range write is not reported as
			// a job that does not exist.
			if n, cErr := ms.jobs.CountDocuments(ctx, bson.M{"jobId": jobID}); cErr == nil && n > 0 {
				return fmt.Errorf("vote index %d is not part of batch job %s", index, jobID)
			}
			return ErrNotFound
		}
		return fmt.Errorf("failed to record batch vote outcome: %w", err)
	}
	if job.Added < job.Total {
		return nil
	}

	// last envelope in: close the job.
	var votes []VoteJobResult
	if job.Result != nil {
		votes = job.Result.Votes
	}
	jobStatus, errs := TerminalVoteBatchStatus(votes)
	closing := bson.M{"status": jobStatus, "completedAt": time.Now(), "errors": errs}
	if jobStatus == JobStatusFailed {
		closing["error"] = fmt.Sprintf("%d of %d votes failed", len(errs), job.Total)
	}
	if _, err := ms.jobs.UpdateOne(ctx, bson.M{"jobId": jobID}, bson.M{"$set": closing}); err != nil {
		return fmt.Errorf("failed to close batch vote job: %w", err)
	}
	return nil
}

// TxJobStaleAfter is how long a pending transaction job may go without a heartbeat from the
// process that runs it before FailInterruptedTxJobs treats that process as gone. Live processes
// heartbeat their jobs well within it (see HeartbeatTxJobs); it is wall-clock based, so it also
// has to absorb the clock skew between replicas. A var so tests can shorten it.
var TxJobStaleAfter = 2 * time.Minute

// HeartbeatTxJobs refreshes the heartbeat of the given pending transaction jobs of this process,
// vouching that a task or waiter in its memory will still finish them. Only the jobs the caller
// actually holds are passed, so a job whose outcome write failed stops being refreshed and is
// eventually swept by FailInterruptedTxJobs. A process calls it periodically, well within
// TxJobStaleAfter. It returns how many jobs were refreshed.
func (ms *MongoStorage) HeartbeatTxJobs(jobIDs []string) (int64, error) {
	if len(jobIDs) == 0 {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	res, err := ms.jobs.UpdateMany(ctx,
		bson.M{"status": JobStatusPending, "instance": ms.instanceID, "jobId": bson.M{"$in": jobIDs}},
		bson.M{"$set": bson.M{"heartbeatAt": time.Now()}},
	)
	if err != nil {
		return 0, fmt.Errorf("failed to heartbeat tx jobs: %w", err)
	}
	return res.ModifiedCount, nil
}

// FailInterruptedTxJobs marks failed every transaction job still pending that no process
// heartbeats anymore: the tx queues are in-memory, so such a job has no worker left to finish it
// (its process stopped, or its worker could not record the outcome) and would stay pending
// forever. Jobs a live process keeps heartbeating, this one included, are left alone — a replica
// starting up must not fail the work of the replicas running next to it. Jobs written before jobs
// carried an owner (no heartbeat) are judged by their age instead. The transactions themselves are never replayed — their outcome
// is unknown (some may have mined), so resubmitting could duplicate them; the status syncer
// reconciles the stored question status against the chain instead. Import jobs carry no status
// field and are untouched. It returns how many jobs were closed.
func (ms *MongoStorage) FailInterruptedTxJobs() (int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()

	cutoff := time.Now().Add(-TxJobStaleAfter)
	orphaned := func() bson.M {
		return bson.M{
			"status": JobStatusPending,
			"$or": bson.A{
				bson.M{"heartbeatAt": bson.M{"$lt": cutoff}},
				bson.M{"heartbeatAt": bson.M{"$exists": false}, "createdAt": bson.M{"$lt": cutoff}},
			},
		}
	}

	// close the still-pending envelopes of batch vote jobs first, so their per-vote entries
	// explain the failure too rather than staying pending inside a failed job.
	interrupted := "interrupted by a service restart or a lost outcome write; the transaction outcome is unknown"
	batchFilter := orphaned()
	batchFilter["type"] = JobTypeRelayVotes
	_, err := ms.jobs.UpdateMany(ctx,
		batchFilter,
		bson.M{"$set": bson.M{
			"result.votes.$[v].status": JobStatusFailed,
			"result.votes.$[v].error":  interrupted,
		}},
		options.UpdateMany().SetArrayFilters([]any{bson.M{"v.status": JobStatusPending}}),
	)
	if err != nil {
		return 0, fmt.Errorf("failed to close interrupted batch vote entries: %w", err)
	}
	// and the still-pending election entries of metadata edit jobs, the parent's included
	metadataFilter := orphaned()
	metadataFilter["type"] = JobTypeSetProcessMetadata
	metadataFilter["result.questions.status"] = JobStatusPending
	if _, err := ms.jobs.UpdateMany(ctx, metadataFilter,
		bson.M{"$set": bson.M{
			"result.questions.$[q].status": JobStatusFailed,
			"result.questions.$[q].error":  interrupted,
		}},
		options.UpdateMany().SetArrayFilters([]any{bson.M{"q.status": JobStatusPending}}),
	); err != nil {
		return 0, fmt.Errorf("failed to close interrupted metadata edit entries: %w", err)
	}
	parentFilter := orphaned()
	parentFilter["type"] = JobTypeSetProcessMetadata
	parentFilter["result.parent.status"] = JobStatusPending
	if _, err := ms.jobs.UpdateMany(ctx, parentFilter, bson.M{"$set": bson.M{
		"result.parent.status": JobStatusFailed,
		"result.parent.error":  interrupted,
	}}); err != nil {
		return 0, fmt.Errorf("failed to close interrupted metadata edit parent entries: %w", err)
	}
	res, err := ms.jobs.UpdateMany(ctx,
		orphaned(),
		bson.M{"$set": bson.M{
			"status":      JobStatusFailed,
			"error":       interrupted,
			"completedAt": time.Now(),
		}},
	)
	if err != nil {
		return 0, fmt.Errorf("failed to close interrupted tx jobs: %w", err)
	}
	return res.ModifiedCount, nil
}

// SetJobStatus records the terminal outcome of a transaction job. On success pass
// the result and an empty errMsg; on failure pass a nil result and the error message.
func (ms *MongoStorage) SetJobStatus(jobID string, status JobStatus, result *JobResult, errMsg string) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()

	set := bson.M{
		"status":      status,
		"completedAt": time.Now(),
	}
	if result != nil {
		set["result"] = result
	}
	if errMsg != "" {
		set["error"] = errMsg
	}

	_, err := ms.jobs.UpdateOne(ctx, bson.M{"jobId": jobID}, bson.M{"$set": set})
	if err != nil {
		return fmt.Errorf("failed to set job status: %w", err)
	}
	return nil
}

// SetJobResult records a job's result while leaving it pending, for a tx job whose outcome is not
// final yet (SetJobStatus records it once it is).
func (ms *MongoStorage) SetJobResult(jobID string, result *JobResult) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.jobs.UpdateOne(ctx, bson.M{"jobId": jobID}, bson.M{"$set": bson.M{"result": result}}); err != nil {
		return fmt.Errorf("failed to set job result: %w", err)
	}
	return nil
}

// CompleteJob updates a job with final results when it completes.
func (ms *MongoStorage) CompleteJob(jobID string, added int, errors []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()

	filter := bson.M{"jobId": jobID}
	update := bson.M{
		"$set": bson.M{
			"added":       added,
			"errors":      errors,
			"completedAt": time.Now(),
		},
	}

	_, err := ms.jobs.UpdateOne(ctx, filter, update)
	if err != nil {
		return fmt.Errorf("failed to complete job: %w", err)
	}

	return nil
}

// UpdateJobProgress records the running count of processed items of an import job WITHOUT marking it
// completed (no completedAt), so a client polling GET /jobs sees live progress. CompleteJob stamps the
// final count + errors + completedAt at the end.
func (ms *MongoStorage) UpdateJobProgress(jobID string, added int) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()

	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()

	_, err := ms.jobs.UpdateOne(ctx, bson.M{"jobId": jobID}, bson.M{"$set": bson.M{"added": added}})
	if err != nil {
		return fmt.Errorf("failed to update job progress: %w", err)
	}
	return nil
}

// Jobs retrieves paginated jobs for an organization from the database.
func (ms *MongoStorage) Jobs(orgAddress common.Address, page, limit int64, jobType *JobType) (int64, []Job, error) {
	if orgAddress.Cmp(common.Address{}) == 0 {
		return 0, nil, ErrInvalidData
	}

	// Create filter
	filter := bson.M{
		"orgAddress": orgAddress,
	}

	// Add job type filter if specified
	if jobType != nil {
		filter["type"] = *jobType
	}

	// sort by creation date descending (newest first)
	findOptions := options.Find().
		SetSort(bson.D{
			{Key: "createdAt", Value: -1},
		})

	return paginatedDocuments[Job](ms.jobs, page, limit, filter, findOptions)
}

// DeleteJobsByOrg removes every job (import and transaction) owned by the given
// organization. Best-effort cleanup used when tearing down an organization.
// Returns the number of deleted job documents.
func (ms *MongoStorage) DeleteJobsByOrg(orgAddress common.Address) (int64, error) {
	if orgAddress.Cmp(common.Address{}) == 0 {
		return 0, ErrInvalidData
	}
	ms.keysLock.Lock()
	defer ms.keysLock.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), bulkTimeout)
	defer cancel()
	res, err := ms.jobs.DeleteMany(ctx, bson.M{"orgAddress": orgAddress})
	if err != nil {
		return 0, fmt.Errorf("failed to delete jobs by org: %w", err)
	}
	return res.DeletedCount, nil
}

// AdoptTxJobs makes this process the one that heartbeats the given pending tx jobs: their records
// outlived the process that created them, and this one will finish them.
func (ms *MongoStorage) AdoptTxJobs(jobIDs []string) error {
	if len(jobIDs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.jobs.UpdateMany(ctx,
		bson.M{"status": JobStatusPending, "jobId": bson.M{"$in": jobIDs}},
		bson.M{"$set": bson.M{"instance": ms.instanceID, "heartbeatAt": time.Now()}},
	); err != nil {
		return fmt.Errorf("failed to adopt tx jobs: %w", err)
	}
	return nil
}

// FinishTxJob records the terminal status of a tx job while it is still pending, reporting whether
// it was: a job a sweep already failed is never turned around.
func (ms *MongoStorage) FinishTxJob(jobID string, status JobStatus, errMsg string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	set := bson.M{"status": status, "completedAt": time.Now()}
	if errMsg != "" {
		set["error"] = errMsg
	}
	res, err := ms.jobs.UpdateOne(ctx, bson.M{"jobId": jobID, "status": JobStatusPending}, bson.M{"$set": set})
	if err != nil {
		return false, fmt.Errorf("failed to finish tx job: %w", err)
	}
	return res.MatchedCount > 0, nil
}

// SetJobResultStatus sets result.status of a pending job.
func (ms *MongoStorage) SetJobResultStatus(jobID, status string) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.jobs.UpdateOne(ctx, bson.M{"jobId": jobID, "status": JobStatusPending},
		bson.M{"$set": bson.M{"result.status": status}}); err != nil {
		return fmt.Errorf("failed to set job result status: %w", err)
	}
	return nil
}

// SetJobQuestionEntry replaces the entry of entry.QuestionID in a pending job's result.questions.
func (ms *MongoStorage) SetJobQuestionEntry(jobID string, entry QuestionJobResult) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.jobs.UpdateOne(ctx,
		bson.M{"jobId": jobID, "status": JobStatusPending},
		bson.M{"$set": bson.M{"result.questions.$[q]": entry}},
		options.UpdateOne().SetArrayFilters([]any{bson.M{"q.questionId": entry.QuestionID}}),
	); err != nil {
		return fmt.Errorf("failed to set job question entry: %w", err)
	}
	return nil
}

// SetJobParentEntry sets a pending job's result.parent, the outcome of the process's parent election.
func (ms *MongoStorage) SetJobParentEntry(jobID string, entry QuestionJobResult) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.jobs.UpdateOne(ctx,
		bson.M{"jobId": jobID, "status": JobStatusPending},
		bson.M{"$set": bson.M{"result.parent": entry}},
	); err != nil {
		return fmt.Errorf("failed to set job parent entry: %w", err)
	}
	return nil
}

// DeleteJob removes a job, for a request refused after creating it.
func (ms *MongoStorage) DeleteJob(jobID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	if _, err := ms.jobs.DeleteOne(ctx, bson.M{"jobId": jobID}); err != nil {
		return fmt.Errorf("failed to delete job: %w", err)
	}
	return nil
}

// PendingJobIDs returns the ids of the pending jobs of the given types.
func (ms *MongoStorage) PendingJobIDs(types ...JobType) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), bulkTimeout)
	defer cancel()
	cur, err := ms.jobs.Find(ctx, bson.M{"status": JobStatusPending, "type": bson.M{"$in": types}},
		options.Find().SetProjection(bson.M{"jobId": 1}))
	if err != nil {
		return nil, fmt.Errorf("failed to find pending jobs: %w", err)
	}
	var jobs []Job
	if err := cur.All(ctx, &jobs); err != nil {
		return nil, fmt.Errorf("failed to decode pending jobs: %w", err)
	}
	ids := make([]string, len(jobs))
	for i := range jobs {
		ids[i] = jobs[i].JobID
	}
	return ids, nil
}
