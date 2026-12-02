"""A small text and vector search workload with a predictable effect on the mongot query metrics.

It needs no external dataset or embedding provider: the documents carry a synthetic
VECTOR_DIMENSIONS-float embedding and the vector queries use a literal query vector."""

import random
from dataclasses import dataclass

import pymongo.errors
from pymongo.operations import SearchIndexModel
from tests import test_logger
from tests.common.search.search_tester import SearchTester

logger = test_logger.get_test_logger(__name__)

DATABASE_NAME = "metrics_forwarder"
COLLECTION_NAME = "workload"
TEXT_INDEX_NAME = "text_index"
VECTOR_INDEX_NAME = "vector_index"
VECTOR_DIMENSIONS = 4

TEXT_QUERY = [
    {"$search": {"index": TEXT_INDEX_NAME, "text": {"query": "workload", "path": "plot"}}},
    {"$limit": 5},
]
VECTOR_QUERY = [
    {
        "$vectorSearch": {
            "index": VECTOR_INDEX_NAME,
            "path": "embedding",
            "queryVector": [0.5] * VECTOR_DIMENSIONS,
            "numCandidates": 20,
            "limit": 5,
        }
    }
]
# Queries mongot itself rejects, which is what its invalid query counters count.
INVALID_TEXT_QUERY = [{"$search": {"index": TEXT_INDEX_NAME, "text": {"query": "workload"}}}]
INVALID_VECTOR_QUERY = [{"$vectorSearch": {**VECTOR_QUERY[0]["$vectorSearch"], "queryVector": [0.5, 0.5]}}]


@dataclass
class QueryCounts:
    succeeded: int = 0
    rejected: int = 0


class SearchWorkload:
    def __init__(self, tester: SearchTester, shard_collection: bool = False):
        self.tester = tester
        self.collection = tester.client[DATABASE_NAME][COLLECTION_NAME]
        self.shard_collection = shard_collection
        self.text = QueryCounts()
        self.vector = QueryCounts()

    def prepare(self, document_count: int = 200, timeout: int = 300):
        """Seeds the collection (distributed over all shards when shard_collection is set, so
        that every shard's mongot answers queries) and waits for both search indexes."""
        missing = document_count - self.collection.count_documents({})
        if missing > 0:
            rng = random.Random(COLLECTION_NAME)
            self.collection.insert_many(
                [
                    {
                        "title": f"workload document {i}",
                        "plot": "a document searched by the metrics forwarder workload",
                        "embedding": [rng.uniform(0.1, 1.0) for _ in range(VECTOR_DIMENSIONS)],
                    }
                    for i in range(missing)
                ]
            )
        if self.shard_collection:
            self.tester.shard_and_distribute_collection(DATABASE_NAME, COLLECTION_NAME)

        existing = {index["name"] for index in self.collection.list_search_indexes()}
        models = [
            SearchIndexModel(definition={"mappings": {"dynamic": True}}, name=TEXT_INDEX_NAME),
            SearchIndexModel(
                definition={
                    "fields": [
                        {
                            "type": "vector",
                            "path": "embedding",
                            "numDimensions": VECTOR_DIMENSIONS,
                            "similarity": "cosine",
                        }
                    ]
                },
                name=VECTOR_INDEX_NAME,
                type="vectorSearch",
            ),
        ]
        to_create = [model for model in models if model.document["name"] not in existing]
        if to_create:
            self.collection.create_search_indexes(to_create)
        self.tester.wait_for_search_indexes_ready(DATABASE_NAME, COLLECTION_NAME, timeout=timeout)

    def run_queries(self, rounds: int = 3):
        """Issues valid text and vector queries plus one invalid query of each kind."""
        for _ in range(rounds):
            self._query(self.text, TEXT_QUERY, valid=True)
            self._query(self.vector, VECTOR_QUERY, valid=True)
        self._query(self.text, INVALID_TEXT_QUERY, valid=False)
        self._query(self.vector, INVALID_VECTOR_QUERY, valid=False)

    def _query(self, counts: QueryCounts, pipeline: list[dict], valid: bool):
        try:
            self.collection.aggregate(pipeline).to_list()
        except pymongo.errors.OperationFailure as e:
            if valid:
                logger.warning(f"search query failed and is not counted: {e}")
            else:
                counts.rejected += 1
            return
        if valid:
            counts.succeeded += 1
        else:
            logger.warning(f"invalid search query was not rejected: {pipeline}")

    def minimum_counter_totals(self, include_rejected: bool) -> dict[str, int]:
        """The least each mongot query counter must add up to over all mongot hosts. Every query
        counts at least once: mongot also counts rejected queries in its totals, and a sharded
        query counts once per shard that answers it."""
        totals = {
            "mongot.query.total": self.text.succeeded,
            "mongot.query.vector_search.total": self.vector.succeeded,
        }
        if include_rejected:
            totals["mongot.query.failed.total"] = self.text.rejected
            totals["mongot.query.vector_search.failed.total"] = self.vector.rejected
        return totals
